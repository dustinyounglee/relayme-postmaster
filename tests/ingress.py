"""HTTPS -> offline queue -> real Postmaster LMTP -> IMAPS, loopback only."""
import base64
import hashlib
import hmac
import http.client
import imaplib
import json
import os
from pathlib import Path
import secrets
import smtplib
import socket
import sqlite3
import ssl
import subprocess
import tempfile
import time
from contextlib import ExitStack, closing


def port():
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        return s.getsockname()[1]


def launch(args, listener):
    p = subprocess.Popen(args, env=env)
    stack.callback(p.wait)
    stack.callback(p.kill)
    for _ in range(150):
        assert p.poll() is None, 'startup failed'
        try:
            with socket.create_connection(('127.0.0.1', listener), timeout=1) as s:
                with tls.wrap_socket(s, server_hostname='localhost'):
                    return p
        except ConnectionRefusedError:
            time.sleep(.1)
    raise TimeoutError('listener')


def submit(i, task, expected=202, nonce=None, recipient=None, sender='<>'):
    fields = [str(i), str(int(time.time())), nonce or secrets.token_hex(16), task,
              sender, recipient or users[i], str(len(raw)), hashlib.sha256(raw).hexdigest()]
    canonical = '\n'.join(['RM-INBOUND-1', 'POST', '/v1/inbound'] + fields)
    fields.append(hmac.digest(keys[i], canonical.encode(), 'sha256').hex())
    headers = {'Content-Type': 'message/rfc822'}
    for name, value in zip('Key Time Nonce ID From To Size SHA256 Signature'.split(), fields):
        headers['X-RM-'+name] = value
    with closing(http.client.HTTPSConnection('127.0.0.1', https, context=tls, timeout=10)) as c:
        c.request('POST', '/v1/inbound', raw, headers)
        r = c.getresponse()
        data = json.loads(r.read())
        assert r.status == expected, (r.status, data)
        if expected == 202:
            assert data == {'id': task, 'status': 'queued'}


class LMTP(smtplib.LMTP):
    def _get_socket(self, host, port, timeout):
        return tls.wrap_socket(socket.create_connection((host, port), timeout), server_hostname=host)


with tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
    root = Path(tmp)
    ports = {k: port() for k in ('IMAPS', 'SMTPS', 'SUBMISSION', 'LMTP', 'ADMIN_ADDR')}
    https = port()
    env = dict(os.environ, PM_DATA=str(root), PM_HOSTNAME='mail.example.test', PM_MODE='direct', PM_GATEWAY_IP='')
    env.update({'PM_'+k: f'127.0.0.1:{v}' for k, v in ports.items()})
    (root/'tls').mkdir()
    cert, key = root/'tls/fullchain.pem', root/'tls/privkey.pem'
    subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
                    '-keyout', key, '-out', cert, '-subj', '/CN=localhost', '-addext',
                    'subjectAltName=DNS:localhost,IP:127.0.0.1'], check=True, stderr=subprocess.PIPE)
    tls = ssl.create_default_context(cafile=str(cert))
    users = ['blind@example.test', 'blind@second.test']
    keys = [secrets.token_bytes(32) for _ in users]
    password = secrets.token_hex(16)
    config = root/'config.json'
    routes = []
    for i, addr in enumerate(users):
        subprocess.run(['./bin/postmaster-v2', 'mailbox-set', addr], env=env, check=True,
                       input=password+'\n', text=True)
        routes.append(dict(Domain=addr.split('@')[1], Target=env['PM_LMTP'], CA=str(cert),
                           Recipients=[addr], Keys=[dict(Name=str(i), SecretHex=keys[i].hex())]))
    routes[0]['Recipients'].append('stale@example.test')
    config.write_text(json.dumps(dict(Listen=f'127.0.0.1:{https}', Cert=str(cert), KeyFile=str(key),
                                      Data=str(root/'queue'), Routes=routes)))
    fixture = json.loads(Path('internal/server/testdata/ingress-v1.json').read_text())
    raw = base64.b64decode(fixture['mimeBase64']).replace(b'--test--\r\n', b'--test--\r\n.dot\r\n')
    args = ['./bin/ingress', config]
    p = launch(args, https)
    first, second = ['rm1-'+secrets.token_hex(32) for _ in users]
    nonce = secrets.token_hex(16)
    submit(0, first, 403, recipient=users[1])
    submit(0, first, 404, recipient='unknown@example.test')
    submit(0, first, nonce=nonce)
    # Kill between attempts, not during a six-minute lease (covered in Go).
    db = stack.enter_context(closing(sqlite3.connect(root/'queue/ingress.db')))
    for _ in range(50):
        attempts, due = db.execute('select attempts,due from jobs').fetchone()
        if attempts and due < time.time()+60:
            break
        time.sleep(.1)
    else:
        raise AssertionError('first offline attempt not rescheduled')
    p.kill()
    p.wait()
    launch(args, https)
    submit(0, first, 409, nonce=nonce)
    submit(0, first)
    submit(0, first, 409, sender='other@example.test')
    submit(0, second)
    submit(1, first)
    for _ in range(50):
        if db.execute('select count(*) from jobs where attempts>0 and due<?', (time.time()+60,)).fetchone()[0] == 3:
            break
        time.sleep(.1)
    else:
        raise AssertionError('offline tasks not rescheduled')
    launch(['./bin/postmaster-v2', 'serve'], ports['LMTP'])
    # Seed a committed copy as if the adapter died before recording LMTP success.
    with LMTP('127.0.0.1', ports['LMTP'], timeout=5) as c:
        c.sendmail('', users[0], raw, mail_options=['ENVID='+first])
    for _ in range(200):
        if db.execute("select count(*) from jobs where state='done'").fetchone()[0] == 3:
            break
        time.sleep(.1)
    else:
        raise AssertionError(db.execute('select state,attempts from jobs').fetchall())
    submit(0, first)
    assert db.execute('select count(*) from chunks').fetchone()[0] == 0
    submit(0, 'rm1-'+secrets.token_hex(32), recipient='stale@example.test')
    for _ in range(50):
        if db.execute("select count(*) from jobs join chunks on jobs.num=chunks.job where state='quarantine'").fetchone()[0] == 1:
            break
        time.sleep(.1)
    else:
        raise AssertionError('LMTP 550 did not quarantine the original')
    for addr, count in zip(users, [2, 1]):
        with imaplib.IMAP4_SSL('127.0.0.1', ports['IMAPS'], ssl_context=tls, timeout=10) as c:
            c.login(addr, password)
            assert c.select('INBOX') == ('OK', [str(count).encode()])
            for i in range(count):
                assert c.fetch(str(i+1), '(BODY.PEEK[])')[1][0][1] == raw
    print('PASS signed HTTPS, restart, offline retry, ENVID dedup, resend, two domains, exact MIME')
