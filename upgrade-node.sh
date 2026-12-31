#!/usr/bin/env bash
# xboard-node 补丁版一键升级脚本(公开仓库, 无需 token)
# 用法: bash upgrade-node.sh           — 升级到最新 release
#       VERSION=v1.13.100 bash upgrade-node.sh  — 指定版本
# 国内服务器网络不佳时可用镜像:
#       GH_PROXY="https://gh-proxy.com/" bash upgrade-node.sh
set -e

REPO="TokensZhuanfa/xboard-node"
GH_PROXY="${GH_PROXY:-}"
case "$(uname -m)" in
  x86_64)  GOARCH=amd64 ;;
  aarch64) GOARCH=arm64 ;;
  *) echo "不支持的架构: $(uname -m)"; exit 1 ;;
esac
ASSET="xboard-node-linux-$GOARCH"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
export REPO ASSET VERSION TMP GH_PROXY

python3 - <<'PYINNER'
import os, sys, json, hashlib, urllib.request

repo, asset = os.environ['REPO'], os.environ['ASSET']
ver, tmp = os.environ.get('VERSION', ''), os.environ['TMP']
proxy = os.environ.get('GH_PROXY', '')
H = {'User-Agent': 'node-upgrade'}

def get_json(url):
    req = urllib.request.Request(url, headers=H)
    return json.loads(urllib.request.urlopen(req, timeout=30).read())

def download(url):
    # github 直链优先, 失败时尝试镜像
    urls = [url]
    if proxy:
        urls.insert(0, proxy.rstrip('/') + '/' + url)
    last = None
    for u in urls:
        try:
            req = urllib.request.Request(u, headers=H)
            return urllib.request.urlopen(req, timeout=600).read()
        except Exception as e:
            last = e
    raise last

try:
    if not ver:
        rel = get_json(f'https://api.github.com/repos/{repo}/releases/latest')
    else:
        rel = get_json(f'https://api.github.com/repos/{repo}/releases/tags/{ver}')
    ver = rel['tag_name']
    print(f'目标版本: {ver}')
    assets = {a['name']: a['browser_download_url'] for a in rel['assets']}
    if asset not in assets:
        print(f'release 中没有 {asset}', file=sys.stderr)
        sys.exit(1)

    print(f'下载 {asset} ...')
    binary = download(assets[asset])
    open(os.path.join(tmp, 'xboard-node'), 'wb').write(binary)

    if 'checksums.txt' in assets:
        sums = download(assets['checksums.txt']).decode()
        want = next((l.split()[0] for l in sums.splitlines() if asset in l), None)
        got = hashlib.sha256(binary).hexdigest()
        if want and want != got:
            print(f'校验和不符! 期望 {want} 实际 {got}', file=sys.stderr)
            sys.exit(1)
        print('sha256 校验通过')
except SystemExit:
    raise
except Exception as e:
    print(f'下载失败: {e}', file=sys.stderr)
    sys.exit(1)
PYINNER

echo "备份并替换 ..."
cp -f /usr/local/bin/xboard-node "/root/xboard-node-backup-$(date +%Y%m%d)" 2>/dev/null || true
systemctl stop xboard-node 2>/dev/null || true
install -m 755 "$TMP/xboard-node" /usr/local/bin/xboard-node
systemctl start xboard-node 2>/dev/null || true
sleep 2
if systemctl is-active --quiet xboard-node; then
  echo "升级完成: $(/usr/local/bin/xboard-node -version 2>/dev/null | head -1 || echo ok)"
else
  echo "启动失败: journalctl -u xboard-node -n 30"
  exit 1
fi
