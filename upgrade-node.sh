#!/usr/bin/env bash
# xboard-node 补丁版一键升级脚本
# 用法: GH_TOKEN=<只读token> [VERSION=v1.x] bash upgrade-node.sh
set -e

REPO="TokensZhuanfa/xboard-node"
case "$(uname -m)" in
  x86_64)  GOARCH=amd64 ;;
  aarch64) GOARCH=arm64 ;;
  *) echo "不支持的架构"; exit 1 ;;
esac
ASSET="xboard-node-linux-$GOARCH"

if [ -z "$GH_TOKEN" ]; then
  echo "错误: 需要 GH_TOKEN 环境变量 (xboard-node 仓库 contents:read token)"
  exit 1
fi

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
export REPO ASSET VERSION GH_TOKEN TMP

python3 - <<'PYINNER'
import os, sys, json, hashlib, urllib.request

repo, asset = os.environ['REPO'], os.environ['ASSET']
token, ver, tmp = os.environ['GH_TOKEN'], os.environ.get('VERSION', ''), os.environ['TMP']
H = {'Authorization': 'token ' + token, 'User-Agent': 'node-upgrade'}

def api(url, raw=False):
    req = urllib.request.Request(url, headers=H)
    d = urllib.request.urlopen(req, timeout=60).read()
    return d if raw else json.loads(d)

try:
    if not ver:
        rel = api(f'https://api.github.com/repos/{repo}/releases/latest')
    else:
        rel = api(f'https://api.github.com/repos/{repo}/releases/tags/{ver}')
    ver = rel['tag_name']
    print(f'目标版本: {ver}')
    assets = {a['name']: a['id'] for a in rel['assets']}
    if asset not in assets:
        print(f'release 中没有 {asset}', file=sys.stderr); sys.exit(1)

    def dl(name):
        aid = assets[name]
        req = urllib.request.Request(
            f'https://api.github.com/repos/{repo}/releases/assets/{aid}',
            headers={**H, 'Accept': 'application/octet-stream'})
        return urllib.request.urlopen(req, timeout=300).read()

    print(f'下载 {asset} ...')
    binary = dl(asset)
    open(os.path.join(tmp, 'xboard-node'), 'wb').write(binary)

    if 'checksums.txt' in assets:
        sums = dl('checksums.txt').decode()
        want = next((l.split()[0] for l in sums.splitlines() if asset in l), None)
        got = hashlib.sha256(binary).hexdigest()
        if want and want != got:
            print(f'校验和不符! 期望 {want} 实际 {got}', file=sys.stderr); sys.exit(1)
        print('sha256 校验通过')
except SystemExit:
    raise
except Exception as e:
    print(f'下载失败: {e}', file=sys.stderr); sys.exit(1)
PYINNER

echo "备份并替换 ..."
cp -f /usr/local/bin/xboard-node "/root/xboard-node-backup-$(date +%Y%m%d)" 2>/dev/null || true
systemctl stop xboard-node 2>/dev/null || true
install -m 755 "$TMP/xboard-node" /usr/local/bin/xboard-node
systemctl start xboard-node 2>/dev/null || true
sleep 2
if systemctl is-active --quiet xboard-node; then
  echo "升级完成"
else
  echo "启动失败: journalctl -u xboard-node -n 30"
  exit 1
fi
