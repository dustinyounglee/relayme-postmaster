"""Black-box first boot and offline administrator recovery. No real credentials."""
import http.client
import imaplib
import json
import os
from pathlib import Path
import secrets
import socket
import ssl
import subprocess
import sys
import tempfile
import time

binary = sys.argv[1] if len(sys.argv) > 1 else './bin/postmaster-v2'

def port():
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        return s.getsockname()[1]


def start():
    proc = subprocess.Popen([binary, 'serve'], env=env)
    for _ in range(150):
        if proc.poll() is not None:
            raise RuntimeError('early exit')
        if (root/'tls/fullchain.pem').exists():
            tls = ssl.create_default_context(cafile=str(root/'tls/fullchain.pem'))
            try:
                with socket.create_connection(('127.0.0.1', ports['ADMIN_ADDR']), 1):
                    return proc, tls
            except OSError:
                pass
        time.sleep(.05)
    proc.kill()
    raise TimeoutError('setup server not ready')


def call(op, expected, data=None, cookie=''):
    conn = http.client.HTTPSConnection('127.0.0.1', ports['ADMIN_ADDR'], context=tls, timeout=20)
    try:
        headers = {'Cookie': cookie, 'Content-Type': 'application/json', 'X-Postmaster': '1'}
        conn.request('POST' if data is not None else 'GET', '/api/v2/'+op,
                     json.dumps(data) if data is not None else None, headers)
        response = conn.getresponse()
        body = response.read()
        assert response.status == expected, (op, response.status, body)
        if op in ('login', 'setup') and expected == 204:
            value = response.getheader('Set-Cookie')
            assert all(k in value for k in ('HttpOnly', 'Secure', 'SameSite=Strict'))
            return value.split(';')[0]
        if expected == 200:
            return json.loads(body)
    finally:
        conn.close()


def stop(proc):
    proc.terminate()
    try:
        assert proc.wait(timeout=12) == 0
    finally:
        if proc.poll() is None:
            proc.kill()


with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    ports = {k: port() for k in ('ADMIN_ADDR', 'LMTP', 'IMAPS', 'SMTPS', 'SUBMISSION')}
    env = dict(os.environ, PM_DATA=directory, PM_MODE='direct', PM_GATEWAY_IP='')
    env.update({'PM_'+k: f'127.0.0.1:{v}' for k, v in ports.items()})
    account = {'username':'operator','password':secrets.token_hex(16)}
    proc, tls = start()
    try:
        assert call('session', 200)['first_mailbox']
        code = subprocess.check_output([binary,'setup-code'],env=env,text=True).strip()
        setup = dict(account, token=code, address='sales@example.test', mail_password=secrets.token_hex(16))
        call('setup',401,dict(setup,token='invalid'))
        call('setup',400,dict(setup,address='broken'))
        session = call('setup',204,setup)
        assert not (root/'admin.token').exists()
        assert account['password'] not in (root/'administrator.json').read_text()
        call('setup',409,setup)
        assert call('mailboxes',200,cookie=session)[0]['address']==setup['address']
        with imaplib.IMAP4_SSL('127.0.0.1',ports['IMAPS'],ssl_context=tls,timeout=8) as c:
            assert c.login(setup['address'], setup['mail_password'])[0]=='OK'
        print('PASS 05.1 empty volume, TLS, one-time setup, first IMAP login',flush=True)
        call('logout',204,{},session)
        call('mailboxes',401,cookie=session)
        old = call('login',204,account)
        for _ in range(5):
            call('login',401,dict(account,password='wrong'))
        call('login',429,account)
        assert call('session',200,cookie=old)['authenticated']
        assert subprocess.run([binary,'admin-reset'],input=b'test-reset-blocked',env=env).returncode != 0
    finally:
        stop(proc)
    new = secrets.token_hex(16)
    subprocess.run([binary,'admin-reset'],input=new.encode(),env=env,check=True)
    proc,tls = start()
    try:
        call('mailboxes',401,cookie=old)
        call('setup',409,setup)
        call('login',401,account)
        fresh = call('login',204,dict(account,password=new))
        assert len(call('mailboxes',200,cookie=fresh))==1
    finally:
        stop(proc)
    print('PASS 05.2 logout, lockout, stopped reset, session invalidation and restart')
