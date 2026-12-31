#!/usr/bin/env bash
# Isolated Compose test: no production volumes, provider credentials or DNS.
set -euo pipefail
cd "$(dirname "$0")/.."
w=$(mktemp -d)
project="pm-m3-$$"
export INGRESS_CONFIG_DIR=$w/config PM_VOLUME=$w/data
export PM_HOSTNAME=mail.example.test PM_ADMIN_ADDR=:12600 COMPOSE_PROFILES=''
mkdir -p "$w/config" "$w/data/tls"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -keyout "$w/config/https-key.pem" -out "$w/config/https-chain.pem" -subj '/CN=localhost' -addext 'subjectAltName=DNS:ingress.example.test,IP:127.0.0.1,DNS:mail.example.test' 2>/dev/null
cp "$w/config/https-key.pem" "$w/data/tls/privkey.pem"; cp "$w/config/https-chain.pem" "$w/data/tls/fullchain.pem"; cp "$w/config/https-chain.pem" "$w/config/lmtp-ca.pem"
sed 's/first/test-1/;s/REPLACE_WITH_64_RANDOM_HEX_DIGITS/000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f/' deploy/cloudflare/ingress.example.json > "$w/config/ingress.json"
cat > "$w/local.yaml" <<'YAML'
services:
  postmaster:
    image: relayme-postmaster:m3-local
    restart: "no"
    ports: !override ['127.0.0.1::1993']
  ingress:
    image: relayme-ingress:m3-local
    restart: "no"
    ports: ['127.0.0.1::9443']
YAML
dc(){ docker compose --env-file /dev/null -p "$project" -f compose.yaml -f compose.ingress.yaml -f "$w/local.yaml" "$@"; }
trap 'dc down -v; rm -rf "$w"' EXIT
if [[ ${INGRESS_SKIP_BUILD:-0} != 1 ]]; then dc build postmaster ingress; fi
pass=$(openssl rand -hex 18)
printf '%s\n' "$pass" | dc run --rm --no-deps -T postmaster mailbox-set blind@example.test
dc up -d --no-build --pull never
export INGRESS_CA=$w/config/https-chain.pem INGRESS_PORT=$(dc port ingress 9443|cut -d: -f2) IMAP=$(dc port postmaster 1993|cut -d: -f2)
node tests/cloudflare.mjs || { dc logs --tail=10;exit 1; }
PASS=$pass python3 - <<'PY'
import imaplib,ssl,os,time,base64,json
raw=base64.b64decode(json.load(open('internal/server/testdata/ingress-v1.json'))['mimeBase64'])
with imaplib.IMAP4_SSL('127.0.0.1',int(os.environ['IMAP']),ssl_context=ssl.create_default_context(cafile=os.environ['INGRESS_CA'])) as c:
 c.login('blind@example.test',os.environ['PASS'])
 for _ in range(20):
  if c.select('INBOX')[1]==[b'1']:break
  time.sleep(0.5)
 assert c.fetch('1','(BODY.PEEK[])')[1][0][1]==raw
 print('PASS Compose LMTP IMAPS exact MIME')
PY
# The admin container can read the sanitized snapshot without the ingress DB.
for _ in {1..18}; do
  if dc cp postmaster:/run/postmaster-status/ingress-status.json "$w/status.json" 2>/dev/null && grep -q '"state":"done"' "$w/status.json"; then break; fi
  sleep 1
done
python3 - "$w/status.json" <<'PY'
import json,sys
text=open(sys.argv[1]).read()
q=json.loads(text)
assert q['mode']=='https' and q['pending']==q['quarantine']==0
assert q['recent'][0]['state']=='done' and 'blind@example.test' not in text
print('PASS Compose shared ingress status: one completed delivery')
PY
