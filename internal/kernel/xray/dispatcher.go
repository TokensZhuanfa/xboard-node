package xray

import (
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtls/xray-core/app/routing"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"golang.org/x/time/rate"

	"github.com/cedar2025/xboard-node/internal/nlog"
)

// LimitDispatcher wraps the instance's routing.Dispatcher to enforce per-user
// admission checks and speed limits before/while requests flow through xray-core.
//
// With the post-features upstream architecture the wrapper is installed by plain
// struct assignment onto instance.Dispatcher before inbounds are created — the
// go:linkname registry hack from the features era is gone.
type LimitDispatcher struct {
	inner routing.Dispatcher

	// limitedUsers: users with device limit > 0, protected by mu.
	mu           sync.RWMutex
	limitedIPs   map[string]map[string]int // email → sourceIP → refcount
	deviceLimits map[string]int            // email → max devices
	emailToUID   map[string]int            // email/uuid → panel user ID

	// unlimitedIPs: users without device limit — sync.Map for lock-free access.
	unlimitedIPs sync.Map // email → *ipCounter

	// speedLimiters: per-user shared token buckets (both directions combined,
	// matching cedar bandwidth-feature semantics). Protected by mu.
	speedLimiters map[string]*rate.Limiter

	// visionMode: when the inbound uses xtls-rprx-vision, stream-level write
	// blocking corrupts the XTLS frame state machine and kills connections.
	// Speed limiting is fundamentally incompatible with vision in a wrapper
	// architecture (cedar hit the same wall), so wrappers degrade to
	// close-tracking only — device admission still applies.
	visionMode atomic.Bool

	connCount atomic.Int64
}

// NewLimitDispatcher wraps inner. inner may be nil when the instance has no
// dispatcher component (should not happen for proxy use).
func NewLimitDispatcher(inner routing.Dispatcher) *LimitDispatcher {
	return &LimitDispatcher{
		inner:         inner,
		limitedIPs:    make(map[string]map[string]int),
		speedLimiters: make(map[string]*rate.Limiter),
	}
}

// ipCounter tracks IPs for unlimited users without any lock.
type ipCounter struct {
	ips sync.Map // sourceIP → *atomic.Int64 (refcount)
}

func (ic *ipCounter) aliveIPs() map[string]bool {
	result := make(map[string]bool)
	ic.ips.Range(func(key, _ interface{}) bool {
		if rv, ok := ic.ips.Load(key); ok && rv.(*atomic.Int64).Load() > 0 {
			result[key.(string)] = true
		}
		return true
	})
	return result
}

// ─── routing.Dispatcher ─────────────────────────────────────────────────────

func (d *LimitDispatcher) Dispatch(ctx context.Context, dest net.Destination) (*buf.Link, error) {
	email, sourceIP, isTCP, err := d.identifyAndCheck(ctx, dest)
	if err != nil {
		return nil, err
	}

	link, err := d.inner.Dispatch(ctx, dest)
	if err != nil {
		if email != "" && isTCP {
			d.delConn(email, sourceIP)
		}
		return nil, err
	}

	if email != "" {
		d.trackLink(ctx, link, email, sourceIP, isTCP)
	}
	return link, nil
}

func (d *LimitDispatcher) DispatchLink(ctx context.Context, dest net.Destination, link *buf.Link) error {
	email, sourceIP, isTCP, err := d.identifyAndCheck(ctx, dest)
	if err != nil {
		return err
	}

	if email != "" {
		d.trackLink(ctx, link, email, sourceIP, isTCP)
	}
	return d.inner.DispatchLink(ctx, dest, link)
}

// identifyAndCheck extracts user identity from the session context, enforces
// device limits, and returns the user's email, source IP, and TCP flag.
func (d *LimitDispatcher) identifyAndCheck(ctx context.Context, dest net.Destination) (email, sourceIP string, isTCP bool, err error) {
	si := session.InboundFromContext(ctx)
	if si == nil || si.User == nil || len(si.User.Email) == 0 {
		return "", "", false, nil
	}
	email = si.User.Email
	sourceIP = si.Source.Address.IP().String()
	isTCP = dest.Network == net.Network_TCP

	if d.checkDeviceLimit(email, sourceIP, isTCP) {
		nlog.Core().Debug("xray: device limit exceeded", "email", email, "ip", sourceIP)
		return "", "", false, errors.New("device limit exceeded for " + email)
	}
	return email, sourceIP, isTCP, nil
}

// trackLink records connection lifecycle and installs the per-user speed
// limiter on both directions of the link.
// link.Reader carries uplink (user → remote), link.Writer downlink (remote → user).
func (d *LimitDispatcher) trackLink(ctx context.Context, link *buf.Link, email, sourceIP string, isTCP bool) {
	d.connCount.Add(1)

	onClose := func() {
		if isTCP {
			d.delConn(email, sourceIP)
		}
		d.connCount.Add(-1)
	}

	limiter := d.limiterFor(email)
	if d.visionMode.Load() {
		limiter = nil
	}

	if limiter != nil {
		link.Writer = &rateLimitWriter{
			Writer:  link.Writer,
			limiter: limiter,
			ctx:     ctx,
			onClose: onClose,
		}
		link.Reader = &rateLimitReader{
			Reader:  link.Reader,
			limiter: limiter,
			ctx:     ctx,
		}
	} else {
		link.Writer = &closeTrackingWriter{
			Writer:  link.Writer,
			onClose: onClose,
		}
	}
}

func (d *LimitDispatcher) limiterFor(email string) *rate.Limiter {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.speedLimiters[email]
}

// ─── Limit management (called by Xray kernel) ───────────────────────────────

// UpdateLimits refreshes device-limit and speed-limit metadata.
// speedBPS maps email → bytes/sec limit (0/absent = unlimited).
// customLimiters optionally supplies shared limiter instances keyed by email;
// when present they take precedence over static bps values.
func (d *LimitDispatcher) UpdateLimits(emailToUID map[string]int, deviceLimits map[string]int, speedBPS map[string]int64, customLimiters map[string]*rate.Limiter) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.emailToUID = emailToUID
	d.deviceLimits = deviceLimits

	d.speedLimiters = make(map[string]*rate.Limiter, len(speedBPS)+len(customLimiters))
	for email, bps := range speedBPS {
		if bps > 0 {
			burst := bps
			if burst < 32*1024 {
				burst = 32 * 1024
			}
			d.speedLimiters[email] = rate.NewLimiter(rate.Limit(bps), int(burst))
		}
	}
	for email, l := range customLimiters {
		if l != nil {
			d.speedLimiters[email] = l
		}
	}
	keys := make([]string, 0, len(d.speedLimiters))
	for k := range d.speedLimiters {
		keys = append(keys, k)
	}
	nlog.Core().Info("xray-diag: UpdateLimits", "speedKeys", keys, "deviceKeys", len(deviceLimits))
}

// SetVisionMode marks whether the inbound negotiates xtls-rprx-vision.
// In vision mode speed wrappers are skipped (see visionMode comment).
func (d *LimitDispatcher) SetVisionMode(on bool) {
	d.visionMode.Store(on)
}

// ResetConns clears all tracked connection state.
func (d *LimitDispatcher) ResetConns() {
	d.mu.Lock()
	d.limitedIPs = make(map[string]map[string]int)
	d.mu.Unlock()

	d.unlimitedIPs.Range(func(key, _ interface{}) bool {
		d.unlimitedIPs.Delete(key)
		return true
	})

	d.connCount.Store(0)
}

// GetConnectionState returns dispatcher-tracked alive IPs and connection count.
func (d *LimitDispatcher) GetConnectionState() (aliveIPs map[int]map[string]bool, connCount int) {
	aliveIPs = make(map[int]map[string]bool)

	// limitedIPs is mutated under mu elsewhere — hold RLock for the whole scan.
	d.mu.RLock()
	emailToUID := d.emailToUID
	for email, ipsMap := range d.limitedIPs {
		uid := emailToUID[email]
		if uid == 0 {
			continue
		}
		ipSet := make(map[string]bool, len(ipsMap))
		for ip := range ipsMap {
			ipSet[ip] = true
		}
		if len(ipSet) > 0 {
			aliveIPs[uid] = ipSet
		}
	}
	d.mu.RUnlock()

	d.unlimitedIPs.Range(func(key, value interface{}) bool {
		email := key.(string)
		uid := emailToUID[email]
		if uid == 0 {
			return true
		}
		ic := value.(*ipCounter)
		if ips := ic.aliveIPs(); len(ips) > 0 {
			if existing, ok := aliveIPs[uid]; ok {
				for ip := range ips {
					existing[ip] = true
				}
			} else {
				aliveIPs[uid] = ips
			}
		}
		return true
	})

	connCount = int(d.connCount.Load())
	return
}

// ─── Internal helpers ───────────────────────────────────────────────────────

func (d *LimitDispatcher) checkDeviceLimit(email, sourceIP string, isTCP bool) bool {
	d.mu.RLock()
	limit, hasLimit := d.deviceLimits[email]
	d.mu.RUnlock()

	if !hasLimit || limit <= 0 {
		if isTCP {
			v, _ := d.unlimitedIPs.LoadOrStore(email, &ipCounter{})
			ic := v.(*ipCounter)
			rv, _ := ic.ips.LoadOrStore(sourceIP, &atomic.Int64{})
			rv.(*atomic.Int64).Add(1)
		}
		return false
	}

	d.mu.RLock()
	ips := d.limitedIPs[email]
	if ips != nil && ips[sourceIP] > 0 {
		d.mu.RUnlock()
		if isTCP {
			d.mu.Lock()
			d.limitedIPs[email][sourceIP]++
			d.mu.Unlock()
		}
		return false
	}

	if ips != nil && len(ips) < limit {
		d.mu.RUnlock()
		if isTCP {
			d.mu.Lock()
			if d.limitedIPs[email] == nil {
				d.limitedIPs[email] = make(map[string]int)
			}
			d.limitedIPs[email][sourceIP]++
			d.mu.Unlock()
		}
		return false
	}
	d.mu.RUnlock()

	d.mu.Lock()
	defer d.mu.Unlock()

	ips = d.limitedIPs[email]
	if ips == nil {
		ips = make(map[string]int)
		d.limitedIPs[email] = ips
	}

	if ips[sourceIP] > 0 {
		if isTCP {
			ips[sourceIP]++
		}
		return false
	}

	if len(ips) < limit {
		if isTCP {
			ips[sourceIP]++
		}
		return false
	}

	ipList := make([]string, 0, len(ips)+1)
	for ip := range ips {
		ipList = append(ipList, ip)
	}
	ipList = append(ipList, sourceIP)
	sort.Strings(ipList)

	for i := 0; i < limit && i < len(ipList); i++ {
		if ipList[i] == sourceIP {
			if isTCP {
				ips[sourceIP]++
			}
			return false
		}
	}
	return true
}

func (d *LimitDispatcher) delConn(email, sourceIP string) {
	if v, ok := d.unlimitedIPs.Load(email); ok {
		ic := v.(*ipCounter)
		if rv, ok := ic.ips.Load(sourceIP); ok {
			counter := rv.(*atomic.Int64)
			if counter.Add(-1) <= 0 {
				ic.ips.Delete(sourceIP)
			}
		}
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if ips, ok := d.limitedIPs[email]; ok {
		ips[sourceIP]--
		if ips[sourceIP] <= 0 {
			delete(ips, sourceIP)
		}
		if len(ips) == 0 {
			delete(d.limitedIPs, email)
		}
	}
}

// ─── writers / readers ──────────────────────────────────────────────────────

type closeTrackingWriter struct {
	buf.Writer
	onClose func()
	closed  atomic.Bool
}

func (w *closeTrackingWriter) Close() error {
	if w.closed.CompareAndSwap(false, true) {
		w.onClose()
	}
	return common.Close(w.Writer)
}

func (w *closeTrackingWriter) Interrupt() {
	if w.closed.CompareAndSwap(false, true) {
		w.onClose()
	}
	common.Interrupt(w.Writer)
}

// rateLimitWriter throttles downlink writes through the per-user shared limiter.
// Design mirrors cedar2025's RateLimitWriter (WaitN before write).
type rateLimitWriter struct {
	buf.Writer
	limiter *rate.Limiter
	ctx     context.Context
	onClose func()
	closed  atomic.Bool
}

func (w *rateLimitWriter) WriteMultiBuffer(mb buf.MultiBuffer) error {
	if err := chargeTokens(w.ctx, w.limiter, int(mb.Len())); err != nil {
		buf.ReleaseMulti(mb)
		return err
	}
	return w.Writer.WriteMultiBuffer(mb)
}

// chargeTokens waits for the full byte count in burst-sized chunks. WaitN
// rejects requests larger than the burst size, so large MultiBuffers must be
// charged iteratively — capping the charge at burst would let oversized writes
// through under-charged and break the rate guarantee.
func chargeTokens(ctx context.Context, limiter *rate.Limiter, total int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	burst := limiter.Burst()
	for total > 0 {
		n := total
		if n > burst {
			n = burst
		}
		if err := limiter.WaitN(ctx, n); err != nil {
			return err
		}
		total -= n
	}
	return nil
}

func (w *rateLimitWriter) Close() error {
	if w.closed.CompareAndSwap(false, true) && w.onClose != nil {
		w.onClose()
	}
	return common.Close(w.Writer)
}

func (w *rateLimitWriter) Interrupt() {
	if w.closed.CompareAndSwap(false, true) && w.onClose != nil {
		w.onClose()
	}
	common.Interrupt(w.Writer)
}

// rateLimitReader throttles uplink reads through the same per-user limiter.
type rateLimitReader struct {
	buf.Reader
	limiter *rate.Limiter
	ctx     context.Context
}

func (r *rateLimitReader) throttle(mb buf.MultiBuffer) (buf.MultiBuffer, error) {
	if err := chargeTokens(r.ctx, r.limiter, int(mb.Len())); err != nil {
		buf.ReleaseMulti(mb)
		return nil, err
	}
	return mb, nil
}

func (r *rateLimitReader) ReadMultiBuffer() (buf.MultiBuffer, error) {
	mb, err := r.Reader.ReadMultiBuffer()
	if err != nil {
		return mb, err
	}
	return r.throttle(mb)
}

// ReadMultiBufferTimeout forwards timeout reads to the underlying reader when
// it supports them — sniffing and mux paths type-assert buf.TimeoutReader, and
// hiding the capability would degrade them to goroutine-based fallback.
func (r *rateLimitReader) ReadMultiBufferTimeout(d time.Duration) (buf.MultiBuffer, error) {
	var mb buf.MultiBuffer
	var err error
	if tr, ok := r.Reader.(buf.TimeoutReader); ok {
		mb, err = tr.ReadMultiBufferTimeout(d)
	} else {
		mb, err = r.Reader.ReadMultiBuffer()
	}
	if err != nil {
		return mb, err
	}
	return r.throttle(mb)
}
