"""Run a local black-box test with a fresh data directory and no live Gateway."""
import secrets
import imaplib
import http.client
import json
import os
from pathlib import Path
import smtplib
import socket
import ssl
import subprocess
import sys
import tempfile
import time

USER = 'alice@example.test'
PASS = secrets.token_hex(16)
OTHER = 'bob@example.test'
MSG = b'From: alice@example.test\r\nTo: bob@example.test\r\nSubject: V2 smoke\r\n\r\nHello from RelayMe.\r\n'


def port():
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        return sock.getsockname()[1]


class SecureLMTP(smtplib.LMTP):
    def _get_socket(self, host, port, timeout):
        return tls.wrap_socket(socket.create_connection((host, port), timeout), server_hostname=host)


def check_inbox(addr, password=PASS):
    with imaplib.IMAP4_SSL('127.0.0.1', ports['IMAPS'], ssl_context=tls, timeout=10) as c:
        c.login(addr, password)
        assert c.select('INBOX') == ('OK', [b'1'])
        result, data = c.fetch('1', '(UID BODY.PEEK[])')
        assert result == 'OK' and data[0][1] == MSG, data
        return c.response('UIDVALIDITY')[1], data[0][0]


def admin(method, path='', body=None, status=200, auth=True):
    conn = http.client.HTTPSConnection('127.0.0.1', ports['ADMIN_ADDR'], context=tls, timeout=6)
    try:
        headers = {'Authorization': 'Bearer ' + token} if auth else {}
        conn.request(method, '/api/v2/mailboxes'+path, json.dumps(body) if body is not None else None, headers)
        res = conn.getresponse()
        data = res.read()
        assert res.status == status, (res.status, data)
        assert PASS.encode() not in data
        if data and status < 400:
            return json.loads(data)
    finally:
        conn.close()


def login_denied(addr, password):
    with imaplib.IMAP4_SSL('127.0.0.1', ports['IMAPS'], ssl_context=tls, timeout=10) as c:
        try:
            c.login(addr, password)
        except imaplib.IMAP4.error:
            return
        raise AssertionError('unexpected IMAP access')


def start():
    p = subprocess.Popen([binary, 'serve'], env=env)
    for _ in range(100):
        if p.poll() is not None:
            raise RuntimeError('early server exit')
        try:
            with SecureLMTP('127.0.0.1', ports['LMTP'], timeout=3):
                return p
        except OSError:
            time.sleep(0.05)
    p.kill()
    raise TimeoutError('LMTP listener')


def stop(p):
    p.terminate()
    try:
        assert p.wait(timeout=8) == 0
    finally:
        if p.poll() is None:
            p.kill()


binary = sys.argv[1] if len(sys.argv) > 1 else './bin/postmaster-v2'
ports = {name: port() for name in ('IMAPS', 'SMTPS', 'SUBMISSION', 'LMTP', 'ADMIN_ADDR')}
with tempfile.TemporaryDirectory() as temp:
    env = dict(os.environ, PM_DATA=temp, PM_HOSTNAME='mail.example.test', PM_MODE='direct', PM_GATEWAY_IP='')
    env.update({'PM_'+k: f'127.0.0.1:{v}' for k, v in ports.items()})
    cert = Path(temp)/'tls'
    cert.mkdir()
    subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
                    '-keyout', cert/'privkey.pem', '-out', cert/'fullchain.pem', '-subj', '/CN=localhost',
                    '-addext', 'subjectAltName=DNS:localhost,IP:127.0.0.1'], check=True, stderr=subprocess.PIPE)
    tls = ssl.create_default_context(cafile=str(cert/'fullchain.pem'))
    for addr in (USER, OTHER):
        subprocess.run([binary, 'mailbox-set', addr], input=PASS+'\n', text=True, env=env, check=True)
    subprocess.run([binary, 'admin-init'], env=env, check=True)
    token = (Path(temp)/'admin.token').read_text().strip()
    added = 'new@second.test'
    updated = secrets.token_hex(16)
    proc = start()
    try:
        admin('GET', status=401, auth=False)
        assert len(admin('GET')) == 2
        admin('POST', body={'address': added, 'password': PASS, 'quota_bytes': 8}, status=201)
        admin('POST', body={'address': added.upper(), 'password': PASS}, status=409)
        admin('PATCH', '/'+added, {'quota_bytes': -1}, 400)
        with SecureLMTP('127.0.0.1', ports['LMTP'], timeout=5) as c:
            c.ehlo_or_helo_if_needed()
            assert c.mail(USER)[0] == c.rcpt(added)[0] == 250
            assert c.data(MSG)[0] == 452
        admin('PATCH', '/'+added, {'quota_bytes': 4096})
        with SecureLMTP('127.0.0.1', ports['LMTP'], timeout=5) as c:
            c.ehlo_or_helo_if_needed()
            assert c.mail(USER)[0] == c.rcpt(added)[0] == c.data(MSG)[0] == 250
        added_uid = check_inbox(added)
        admin('PUT', '/'+added+'/password', {'password': updated}, 204)
        login_denied(added, PASS)
        assert check_inbox(added, updated) == added_uid
        with smtplib.SMTP_SSL('127.0.0.1', ports['SMTPS'], context=tls, timeout=5) as client:
            client.login(added, updated)
            admin('PATCH', '/'+added, {'enabled': False})
            assert client.mail(added)[0] == 553
        login_denied(added, updated)
        with SecureLMTP('127.0.0.1', ports['LMTP'], timeout=5) as c:
            c.ehlo_or_helo_if_needed()
            assert c.mail('outside@example.net')[0] == 250
            assert c.rcpt('unknown@example.test')[0] == 550
            assert c.rcpt(added)[0] == 550
            assert c.rcpt(USER)[0] == c.rcpt(OTHER)[0] == 250
            assert c.data(MSG)[0] == c.getreply()[0] == 250
        original = check_inbox(USER)
        check_inbox(OTHER)
        for kind in ('SMTPS', 'SUBMISSION'):
            if kind == 'SMTPS':
                client = smtplib.SMTP_SSL('127.0.0.1', ports[kind], context=tls, timeout=5)
            else:
                client = smtplib.SMTP('127.0.0.1', ports[kind], timeout=5)
                client.ehlo()
                assert not client.has_extn('auth')
                client.starttls(context=tls)
            with client as c:
                c.login(USER, PASS)
                assert c.mail(OTHER)[0] == 553
                assert c.mail(USER)[0] == c.rcpt(OTHER)[0] == 250
                assert c.data(MSG.replace(USER.encode(), OTHER.encode()))[0] == 553
                assert c.mail(USER)[0] == c.rcpt(OTHER)[0] == 250
                assert c.data(MSG)[0] == 451  # no Gateway, never fake success
    finally:
        stop(proc)
    proc = start()
    try:
        assert check_inbox(USER) == original
        assert admin('GET')[-1] == {'address': added, 'enabled': False, 'quota_bytes': 4096}
        login_denied(added, updated)
        admin('PATCH', '/'+added, {'enabled': True})
        assert check_inbox(added, updated) == added_uid
    finally:
        stop(proc)
    print('PASS: HTTPS administration, quota, password, disable/enable, LMTP, IMAP persistence, SMTP authentication and rejection paths')
