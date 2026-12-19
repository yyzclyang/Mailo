#!/bin/bash
set -euo pipefail

id=${GOOGLE_CLIENT_ID:-}
secret=${GOOGLE_CLIENT_SECRET:-}
unset GOOGLE_CLIENT_ID GOOGLE_CLIENT_SECRET

# 本地只读取两个字段，禁止执行配置内容或混用不同来源的凭据。
if [[ -z "$id$secret" && -z "${GITHUB_ACTIONS:-}" && -f .env ]]; then
	while IFS= read -r line || [[ -n "$line" ]]; do
		line=${line%$'\r'}
		case "$line" in
			GOOGLE_CLIENT_ID=*) id=${line#*=} ;;
			GOOGLE_CLIENT_SECRET=*) secret=${line#*=} ;;
		esac
	done < .env
fi

if [[ -z "$id$secret" && "${GITHUB_EVENT_NAME:-}" != push ]]; then
	echo "未配置 Google 登录，Gmail 仅支持应用专用密码。"
	exec go build "$@"
fi
if [[ ! "$id" =~ ^[A-Za-z0-9._-]+$ || ! "$secret" =~ ^[A-Za-z0-9._-]+$ ]]; then
	echo "请检查 GOOGLE_CLIENT_ID 和 GOOGLE_CLIENT_SECRET，两个字段必须同时配置且不带引号。" >&2
	exit 1
fi

# 临时源码只供本次编译使用，避免在命令参数和构建日志中展开密钥。
tmp=$(mktemp -d)
trap 'rm -f "$tmp/google.go" "$tmp/overlay.json"; rmdir "$tmp"' EXIT
printf 'package mail\nfunc init() { googleClient = googleDesktopClient{ID: "%s", Secret: "%s"} }\n' "$id" "$secret" > "$tmp/google.go"
python3 -c 'import json, sys; print(json.dumps({"Replace": {sys.argv[1]: sys.argv[2]}}))' \
	"$PWD/internal/mail/google_client_generated.go" "$tmp/google.go" > "$tmp/overlay.json"
go build -overlay="$tmp/overlay.json" "$@"
