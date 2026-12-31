"""Loopback submission through Postmaster to a TLS-only test SMTP relay."""
import base64
import imaplib
import http.client
import json
import os
from pathlib import Path
import secrets
import smtplib
import socket
import socketserver
import ssl
import subprocess
import tempfile
import threading
import time
from contextlib import contextmanager

USER = 'sales@lab.example.test'
OTHER = 'other@lab.example.test'
DEST = 'reader@example.test'
PASS = secrets.token_hex(16)
SECRET = secrets.token_hex(24)
RAW = (f'From: {USER}\r\nTo: {DEST}\r\nSubject: test\r\n\r\n.dot\r\n'.encode())


def port():
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        return sock.getsockname()[1]


class LocalLMTP(smtplib.LMTP):
    def _get_socket(self, host, port, timeout):
        return client_tls.wrap_socket(socket.create_connection((host, port), timeout), server_hostname=host)


def check_bounce():
    # Simulate a provider returning a later DSN through the normal inbound path.
    report = (f'From: postmaster@example.test\r\nTo: {USER}\r\nSubject: Delivery failed\r\n'
              'Content-Type: multipart/report; report-type=delivery-status; boundary=dsn\r\n\r\n'
              '--dsn\r\nContent-Type: text/plain\r\n\r\nDelivery failed\r\n'
              '--dsn\r\nContent-Type: message/delivery-status\r\n\r\n'
              'Reporting-MTA: dns; relay.example.test\r\n\r\n'
              f'Final-Recipient: rfc822; {DEST}\r\nAction: failed\r\nStatus: 5.1.1\r\n\r\n--dsn--\r\n').encode()
    with LocalLMTP('127.0.0.1',ports['LMTP'],timeout=4) as c:
        assert c.sendmail('',USER,report) == {}
    with imaplib.IMAP4_SSL('127.0.0.1',ports['IMAPS'],ssl_context=client_tls,timeout=4) as c:
        c.login(USER,PASS)
        assert c.select('INBOX')[1] == [b'1']
        assert c.fetch('1','(BODY.PEEK[])')[1][0][1] == report


class Relay(socketserver.BaseRequestHandler):
    def handle(self):
        srv = self.server
        mode = srv.mode
        srv.connections += 1
        conn = self.request
        conn.settimeout(5)
        try:
            secure = srv.implicit
            if secure:
                conn = upstream.wrap_socket(conn, server_side=True)
            stream = conn.makefile('rb')
            conn.sendall(b'220 test\r\n')
            authenticated = False
            recipients = []
            while line := stream.readline():
                if line.startswith(b'EHLO '):
                    if secure:
                        mech = b'LOGIN' if srv.implicit else b'PLAIN'
                        conn.sendall(b'250-test\r\n250-AUTH '+mech+b'\r\n250 SIZE 1048576\r\n')
                    elif mode == 'downgrade':
                        conn.sendall(b'250-test\r\n250 AUTH PLAIN\r\n')
                    else:
                        conn.sendall(b'250-test\r\n250 STARTTLS\r\n')
                elif line == b'STARTTLS\r\n':
                    conn.sendall(b'220 go\r\n')
                    stream.close()
                    conn = upstream.wrap_socket(conn, server_side=True)
                    secure = True
                    stream = conn.makefile('rb')
                elif line.startswith(b'AUTH '):
                    assert secure
                    if line.startswith(b'AUTH PLAIN '):
                        assert base64.b64decode(line.split()[2]) == b'\0provider\0'+SECRET.encode()
                    else:
                        assert line.startswith(b'AUTH LOGIN')
                        if len(line.split()) == 2:
                            conn.sendall(b'334 VXNlcm5hbWU6\r\n')
                            username = stream.readline()
                        else:
                            username = line.split()[2]
                        assert base64.b64decode(username) == b'provider'
                        conn.sendall(b'334 UGFzc3dvcmQ6\r\n')
                        assert base64.b64decode(stream.readline()) == SECRET.encode()
                    if mode == 'auth':
                        conn.sendall(b'535 '+SECRET.encode()+b'\r\n')
                        return
                    authenticated = True
                    conn.sendall(b'235 ok\r\n')
                elif line.startswith(b'MAIL FROM:'):
                    assert authenticated and line.startswith(f'MAIL FROM:<{USER}>'.encode())
                    conn.sendall(b'250 ok\r\n')
                elif line.startswith(b'RCPT TO:'):
                    recipients.append(line.strip())
                    conn.sendall(b'550 denied\r\n' if b'blocked@' in line else b'250 ok\r\n')
                elif line == b'DATA\r\n':
                    assert authenticated and recipients == [f'RCPT TO:<{DEST}>'.encode()]
                    conn.sendall(b'354 send\r\n')
                    body = bytearray()
                    while True:
                        piece = stream.readline()
                        if not piece:
                            return
                        if piece == b'.\r\n':
                            break
                        body.extend(piece[1:] if piece.startswith(b'..') else piece)
                    assert body == RAW
                    if mode == 'timeout':
                        time.sleep(2)
                        return
                    if mode == 'drop':
                        return
                    if mode in ('451', '554'):
                        conn.sendall(mode.encode()+b' '+SECRET.encode()+b'\r\n')
                        return
                    srv.accepted.append(bytes(body))
                    conn.sendall(b'250 queued\r\n')
                    return
                else:
                    raise AssertionError('unexpected SMTP command')
        except (ssl.SSLError, ConnectionResetError, BrokenPipeError):
            pass
        except Exception as exc:
            srv.errors.append(type(exc).__name__)
        finally:
            conn.close()


@contextmanager
def serve():
    proc = subprocess.Popen(['./bin/postmaster-v2','serve'],env=env,stderr=subprocess.PIPE)
    try:
        for _ in range(100):
            assert proc.poll() is None, 'Postmaster exited'
            try:
                with smtplib.SMTP_SSL('127.0.0.1',ports['SMTPS'],context=client_tls,timeout=3):
                    break
            except ConnectionRefusedError:
                time.sleep(.05)
        else:
            raise TimeoutError('Postmaster')
        yield
    finally:
        proc.terminate()
        logs = proc.communicate(timeout=8)[1]
        assert SECRET.encode() not in logs and PASS.encode() not in logs
        assert not list(data.glob('.submit-*'))


def admin(path, method='GET', body=None, cookie=''):
    c = http.client.HTTPSConnection('127.0.0.1', ports['ADMIN_ADDR'], context=client_tls, timeout=10)
    try:
        c.request(method, '/api/v2/'+path, json.dumps(body) if body else None,
                  {'X-Postmaster':'1','Cookie':cookie, 'Content-Type':'application/json'})
        res = c.getresponse()
        raw = res.read()
        assert SECRET.encode() not in raw and PASS.encode() not in raw and USER.encode() not in raw
        if res.status == 204:
            return res.getheader('Set-Cookie').split(';')[0]
        assert res.status == 200, (path,res.status)
        return json.loads(raw)
    finally:
        c.close()


def probe(expected):
    token_file = data/'admin.token'
    body = dict(username='operator', password=admin_password)
    if token_file.exists():
        body['token'] = token_file.read_text().strip()
    cookie = admin('setup' if 'token' in body else 'login','POST',body)
    before = len(relay.accepted)
    result = admin('overview/smtp-test','POST',cookie=cookie)
    assert result['result'] == expected, result
    assert admin('overview/smtp-test','POST',cookie=cookie)['result'] == 'busy'
    assert len(relay.accepted) == before
    return cookie


def send(want, implicit=True, login=USER, sender=USER, raw=RAW, recipients=None):
    if implicit:
        c = smtplib.SMTP_SSL('127.0.0.1',ports['SMTPS'],context=client_tls,timeout=6)
    else:
        c = smtplib.SMTP('127.0.0.1',ports['SUBMISSION'],timeout=6)
        c.starttls(context=client_tls)
    with c:
        c.ehlo()
        if login:
            c.login(login,PASS)
        code, text = c.mail(sender)
        if code == 250:
            for rcpt in recipients or [DEST]:
                assert c.rcpt(rcpt)[0] == 250
            code, text = c.data(raw)
        assert SECRET.encode() not in text
        assert code == want, (code,want)


with tempfile.TemporaryDirectory() as tmp, socketserver.ThreadingTCPServer(('127.0.0.1',0),Relay) as relay:
    root = Path(tmp)
    data = root/'data'
    tls = data/'tls'
    tls.mkdir(parents=True)
    crt, key = tls/'fullchain.pem', tls/'privkey.pem'
    subprocess.run(['openssl','req','-x509','-newkey','rsa:2048','-nodes','-days','1','-keyout',key,
                    '-out',crt,'-subj','/CN=localhost','-addext','subjectAltName=IP:127.0.0.1'],
                   check=True,stderr=subprocess.PIPE)
    upstream = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    upstream.load_cert_chain(crt,key)
    client_tls = ssl.create_default_context(cafile=str(crt))
    ports = {k:port() for k in ['IMAPS','SMTPS','SUBMISSION','LMTP','ADMIN_ADDR']}
    env = dict(os.environ,PM_DATA=str(data),PM_HOSTNAME='mail.example.test',PM_MODE='direct',
               PM_OUTBOUND='gateway',PM_GATEWAY_IP='',PM_SMTP_CONFIG='')
    env.update({'PM_'+k:f'127.0.0.1:{v}' for k,v in ports.items()})
    for addr in (USER,OTHER):
        subprocess.run(['./bin/postmaster-v2','mailbox-set',addr],env=env,input=PASS+'\n',text=True,check=True)
    admin_password = secrets.token_hex(16)
    relay.mode,relay.connections,relay.errors,relay.accepted = 'ok',0,[],[]
    threading.Thread(target=relay.serve_forever,daemon=True).start()
    with serve():
        send(451)
    cfg = root/'relay.json'
    cfg.touch(mode=0o600)
    env.update(PM_OUTBOUND='smtp',PM_SMTP_CONFIG=str(cfg))
    settings = dict(Host='127.0.0.1',Port=relay.server_address[1],Username='provider',Password=SECRET,
                    Senders=[USER],TimeoutSeconds=1,CA=str(crt))
    for relay.implicit in [True,False]:
        settings['TLS'] = 'implicit' if relay.implicit else 'starttls'
        cfg.write_text(json.dumps(settings))
        with serve():
            cookie = probe('ok')
            before = relay.connections
            send(530,login=None)
            send(553,sender=OTHER)
            send(553,login=OTHER,sender=OTHER)
            send(553,raw=RAW.replace(USER.encode(),OTHER.encode()))
            send(553,raw=b'Sender: other@example.test\r\n'+RAW)
            send(554,raw=b'Bcc: hidden@example.test\r\n'+RAW)
            assert relay.connections == before
            relay.mode='ok'
            send(250,implicit=False)
            send(250)
            if relay.implicit:
                check_bounce()
            send(550,recipients=[DEST,'blocked@example.test'])
            for relay.mode,code in [('451',451),('554',550),('auth',451),('drop',451),('timeout',451)]:
                send(code)
            overview = admin('overview',cookie=cookie)
            assert overview['outbound'] == 'smtp'
            entries = overview['submissions']
            assert [e['code'] for e in entries[:8]] == [451,451,451,550,451,550,250,250], entries
            assert all(e['trace'] for e in entries)
            if not relay.implicit:
                relay.mode='downgrade'
                send(451)
        relay.mode='auth'
        with serve():
            probe('auth')
        relay.mode='ok'
        cfg.write_text(json.dumps(dict(settings,CA='')))
        with serve():
            probe('tls')
            send(451)
    relay.shutdown()
    assert not relay.errors, relay.errors
    assert relay.accepted == [RAW]*4
    print('PASS SMTP admin probes, cooldown and redacted history; 465/587, implicit/STARTTLS, LOGIN/PLAIN, sender ACL, TLS, RCPT, synthetic DSN, errors and timeouts')
