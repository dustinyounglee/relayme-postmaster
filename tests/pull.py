"""Actual pull binary through a loopback HTTPS proxy emulating R2, then LMTP and IMAP."""
import base64
from contextlib import ExitStack
import http.server
import imaplib
import json
import os
from pathlib import Path
import secrets
import socket
import sqlite3
import ssl
import subprocess
import tempfile
import threading
import time


def port():
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        return s.getsockname()[1]


def launch(args):
    p = subprocess.Popen(args, env=env, stderr=subprocess.DEVNULL)
    stack.callback(p.wait)
    stack.callback(p.kill)
    return p


class R2(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_CONNECT(self):
        assert self.path == host+':443'
        self.send_response_only(200)
        self.end_headers()
        with server_tls.wrap_socket(self.connection, server_side=True) as conn:
            self.connection = conn
            self.rfile = conn.makefile('rb')
            self.wfile = conn.makefile('wb')
            self.handle_one_request()
            self.wfile.flush()

    def do_GET(self):
        assert '/auto/s3/aws4_request' in self.headers['Authorization']
        self.send_response(200)
        if self.path.startswith('/fixture/?'):
            entry = '' if deleted.is_set() else f'<Contents><Key>{key}</Key></Contents>'
            body = f'<ListBucketResult>{entry}</ListBucketResult>'.encode()
        else:
            assert self.path == '/fixture/'+key
            body = raw
            for name, value in meta.items():
                self.send_header('X-Amz-Meta-'+name, value)
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_DELETE(self):
        assert self.path == '/fixture/'+key
        with sqlite3.connect(root/'queue/ingress.db') as db:
            assert db.execute('select count(*) from jobs').fetchone()[0] == 1
        if not failed.is_set():
            self.send_error(503)
            failed.set()
            return
        self.send_response(204)
        self.end_headers()
        deleted.set()


with tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
    root = Path(tmp)
    user = 'blind@example.test'
    password = secrets.token_hex(16)
    account = 'a'*32
    host = account+'.r2.cloudflarestorage.com'
    ports = {k:port() for k in ('IMAPS','LMTP','SMTPS','SUBMISSION','ADMIN_ADDR')}
    data = root/'mail'
    (data/'tls').mkdir(parents=True)
    crt, private = data/'tls/fullchain.pem', data/'tls/privkey.pem'
    subprocess.run(['openssl','req','-x509','-newkey','rsa:2048','-nodes','-days','1','-keyout',private,
                    '-out',crt,'-subj','/CN=localhost','-addext','subjectAltName=IP:127.0.0.1,DNS:'+host],
                   check=True, stderr=subprocess.PIPE)
    server_tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    server_tls.load_cert_chain(crt, private)
    client_tls = ssl.create_default_context(cafile=str(crt))
    fixture = json.loads(Path('internal/server/testdata/ingress-v1.json').read_text())
    raw = base64.b64decode(fixture['mimeBase64'])
    task = 'rm1-'+secrets.token_hex(32)
    key = 'pull/'+task
    meta = json.loads(subprocess.check_output(['node','--input-type=module','-e', '''
        import {pullMetadata} from './deploy/cloudflare/worker.mjs';
        import fs from 'node:fs';
        const v=JSON.parse(fs.readFileSync('internal/server/testdata/ingress-v1.json'));
        const h=v.requests[3].headers;
        console.log(JSON.stringify(await pullMetadata({KEY_NAME:h.Key,SECRET_HEX:v.keyHex},
          process.argv[1],h.From,h.To,h.Size,h.SHA256,String(Math.floor(Date.now()/1000)))));
    ''',task]))
    failed, deleted = threading.Event(), threading.Event()
    proxy = stack.enter_context(http.server.ThreadingHTTPServer(('127.0.0.1',0),R2))
    threading.Thread(target=proxy.serve_forever,daemon=True).start()
    stack.callback(proxy.shutdown)
    env = dict(os.environ, PM_DATA=str(data), PM_MODE='direct', PM_GATEWAY_IP='', PM_OUTBOUND='gateway',
               PM_SMTP_CONFIG='', PM_HOSTNAME='mail.example.test', NO_PROXY='', no_proxy='',
               HTTPS_PROXY=f'http://127.0.0.1:{proxy.server_port}')
    env.update({'PM_'+k:f'127.0.0.1:{v}' for k,v in ports.items()})
    cfg = root/'ingress.json'
    route = dict(Domain='example.test',Target=env['PM_LMTP'],CA=str(crt),Recipients=[user],
                 Keys=[dict(Name='test-1',SecretHex=fixture['keyHex'])],
                 Pull=dict(AccountID=account,Bucket='fixture',AccessKeyID='sample',SecretAccessKey='dummy',IntervalSeconds=60))
    cfg.touch(mode=0o600)
    cfg.write_text(json.dumps(dict(Data=str(root/'queue'),Routes=[route])))
    subprocess.run(['./bin/postmaster-v2','mailbox-set',user],input=password+'\n',text=True,env=env,check=True)
    testbin = root/'ingress.test'
    subprocess.run(['go','test','-c','-o',testbin,'./cmd/ingress'],check=True)
    status = root/'status'
    status.mkdir()
    def check_snapshot(retained):
        path = status/'ingress-status.json'
        for _ in range(80):
            if path.exists():
                text = path.read_text()
                assert user not in text and task not in text and fixture['keyHex'] not in text
                report = json.loads(text)
                if report['pull']['at'] and report['pull']['retained'] == retained:
                    assert report['pull']['failed'] == report['pull']['incomplete'] == 0
                    assert report['pending'] == 1 and report['quarantine'] == 0
                    return
            time.sleep(.2)
        raise AssertionError('missing pull status')
    env.update(PM_STATUS_DIR=str(status), TEST_PULL_CONFIG=str(cfg),TEST_PULL_CA=str(crt))
    args = [testbin,'-test.run=^TestPullProcess$']
    p = launch(args)
    assert failed.wait(10), 'missing first DELETE'
    check_snapshot(1)
    p.kill()
    p.wait()
    launch(args)
    assert deleted.wait(10), 'no re-ack after restart'
    check_snapshot(0)
    launch(['./bin/postmaster-v2','serve'])
    for _ in range(260):
        with sqlite3.connect(root/'queue/ingress.db') as db:
            if db.execute('select state from jobs').fetchall() == [('done',)]:
                break
        time.sleep(.2)
    else:
        raise AssertionError('not delivered')
    with imaplib.IMAP4_SSL('127.0.0.1',ports['IMAPS'],ssl_context=client_tls,timeout=5) as c:
        c.login(user,password)
        assert c.select('INBOX')[1] == [b'1']
        assert c.fetch('1','(BODY.PEEK[])')[1][0][1] == raw
    print('PASS Worker signature -> simulated R2 TLS -> failed DELETE -> restart -> one exact IMAP copy')
