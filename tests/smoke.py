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
        headers = {'X-Postmaster':'1'}
        if auth: headers['Cookie'] = cookie
        conn.request(method, '/api/v2/mailboxes'+path, json.dumps(body) if body is not None else None, headers)
        res = conn.getresponse()
        data = res.read()
        assert res.status == status, (res.status, data)
        assert PASS.encode() not in data
        if data and status < 400:
            return json.loads(data)
    finally:
        conn.close()


def authenticate(setup=False):
    conn = http.client.HTTPSConnection('127.0.0.1', ports['ADMIN_ADDR'], context=tls, timeout=15)
    try:
        data = dict(username='operator', password=admin_pass)
        if setup:
            data['token'] = token
        conn.request('POST','/api/v2/'+('setup' if setup else 'login'), json.dumps(data), {'X-Postmaster':'1'})
        r = conn.getresponse()
        assert r.status==204,r.status
        return r.getheader('Set-Cookie').split(';')[0]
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


def org_test():
    def call(path='org', body=None, session=cookie, status=200):
        conn = http.client.HTTPSConnection('127.0.0.1', ports['ADMIN_ADDR'], context=tls, timeout=15)
        try:
            conn.request('POST' if body is not None else 'GET', '/api/v2/'+path,
                         json.dumps(body) if body is not None else None, {'X-Postmaster':'1','Cookie':session})
            res = conn.getresponse()
            data = res.read()
            assert res.status == status, (res.status, path, data[:120])
            if path == 'login' and status == 204:
                return res.getheader('Set-Cookie').split(';')[0]
            if res.getheader('Content-Disposition'):
                assert 'attachment' in res.getheader('Content-Disposition')
                return data
            if data and status == 200:
                return json.loads(data)
        finally:
            conn.close()

    def change(action, session=cookie, status=204, **kw):
        call(body=dict(action=action, **kw), session=session, status=status)

    password = secrets.token_hex(16)
    change('company', name='Example')
    for name, parent in [('Sales',0),('East',1),('Other',0)]:
        change('department', name=name, department=parent)
    sessions = []
    for login, department, role in [('lead',1,'manager'),('first',2,'member'),('second',1,'member'),('outside',3,'admin')]:
        change('employee', login=login, name=login, department=department, role=role, password=password)
        sessions.append(call('login', dict(username='@'+login,password=password), '', 204))
    lead, first, second, outside = sessions
    change('assign', address=USER, target=1)
    change('assign', address=OTHER, target=2)
    assert [u['Login'] for u in call(session=lead)['Employees']] == ['lead','first','second']
    assert not call(session=first)['Employees']
    for s in sessions:
        call('mailboxes', session=s, status=403)
        call('mailboxes/details',session=s,status=403)
        call('mailboxes/audit',session=s,status=403)
        call('overview',session=s,status=403)
        call('settings/smtp',session=s,status=403)
        call('overview/smtp-test',{},s,403)
        call('mailboxes', {}, s, 403)
    change('employee',outside,403,id=4,role='admin',department=1,name='bad')
    change('share',outside,403,address=USER,target=3)
    change('share',lead,403,address=USER,target=4)
    change('employee',id=1,name='lead',department=1,role='member')
    change('share',lead,403,address=USER,target=2)
    change('employee',id=1,name='lead',department=1,role='manager')
    change('share',first,403,address=OTHER,target=3)
    change('depart',lead,403,id=2,target=3)
    inbox = 'inbox?address='+USER
    call(inbox, session=outside, status=403)
    for uid,s in [(2,first),(3,second)]:
        change('share',lead,address=USER,target=uid)
        mid = call(inbox,session=s)[0]['ID']
        assert call(inbox+'&message='+str(mid),session=s) == MSG
    change('unshare',lead,address=USER,target=2)
    call(inbox+'&message='+str(mid), session=first,status=403)
    change('share',lead,address=USER,target=2)
    call('inbox?address='+OTHER+'&message=1', session=second,status=403)
    change('depart',id=2,target=2,status=400)
    old = imaplib.IMAP4_SSL('127.0.0.1',ports['IMAPS'],ssl_context=tls,timeout=5)
    old.login(OTHER,PASS)
    change('depart',id=2,target=3)
    try:
        old.noop()
    except (imaplib.IMAP4.abort, ConnectionError, ssl.SSLError):
        pass
    else:
        raise AssertionError('departed session survived')
    old.shutdown()
    login_denied(OTHER,PASS)
    call(session=first,status=401)
    call('login',dict(username='@first',password=password),'',401)
    assert call('inbox?address='+OTHER,session=second)
    assert call(inbox,session=second)
    admin('PUT','/'+OTHER+'/password',{'password':PASS},204)
    print('PASS staff roles, department isolation, shared EML, revocation and handover')


binary = sys.argv[1] if len(sys.argv) > 1 else './bin/postmaster-v2'
ports = {name: port() for name in ('IMAPS', 'SMTPS', 'SUBMISSION', 'LMTP', 'ADMIN_ADDR')}
with tempfile.TemporaryDirectory() as temp:
    source = Path(temp)/'source'
    source.mkdir()
    archive = Path(temp)/'mail.pmb'
    env = dict(os.environ, PM_DATA=str(source), PM_HOSTNAME='mail.example.test', PM_MODE='direct', PM_GATEWAY_IP='')
    env.update({'PM_'+k: f'127.0.0.1:{v}' for k, v in ports.items()})
    cert = source/'tls'
    cert.mkdir()
    subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
                    '-keyout', cert/'privkey.pem', '-out', cert/'fullchain.pem', '-subj', '/CN=localhost',
                    '-addext', 'subjectAltName=DNS:localhost,IP:127.0.0.1'], check=True, stderr=subprocess.PIPE)
    tls = ssl.create_default_context(cafile=str(cert/'fullchain.pem'))
    for addr in (USER, OTHER):
        subprocess.run([binary, 'mailbox-set', addr], input=PASS+'\n', text=True, env=env, check=True)
    subprocess.run([binary, 'admin-init'], env=env, check=True)
    token = (source/'admin.token').read_text().strip()
    admin_pass = secrets.token_hex(16)
    added = 'new@second.test'
    updated = secrets.token_hex(16)
    proc = start()
    try:
        assert subprocess.run([binary,'backup',archive], env=env).returncode != 0
        assert not archive.exists()
        admin('GET', status=401, auth=False)
        cookie = authenticate(True)
        assert len(admin('GET')) == 2
        admin('POST', body={'address': added, 'password': PASS, 'quota_bytes': 8}, status=201)
        admin('POST', body={'address': added.upper(), 'password': PASS}, status=409)
        admin('PATCH', '/'+added, {'quota_bytes': -1}, 400)
        with SecureLMTP('127.0.0.1', ports['LMTP'], timeout=5) as c:
            c.ehlo_or_helo_if_needed()
            assert c.mail(USER)[0] == c.rcpt(added)[0] == 250
            assert c.data(MSG)[0] == 452
        alias = 'inbox@second.test'
        alias_path = '/'+added+'/alias'
        admin('PUT',alias_path,{'alias':'x@example.test','active':True},400)
        admin('PUT',alias_path,{'alias':added,'active':True},409)
        admin('PUT',alias_path,{'alias':alias.upper(),'active':True},204)
        admin('POST',body={'address':alias,'password':PASS},status=409)
        login_denied(alias,PASS)
        with SecureLMTP('127.0.0.1', ports['LMTP'], timeout=5) as c:
            c.ehlo_or_helo_if_needed()
            assert c.mail(USER)[0] == c.rcpt(alias)[0] == 250
            assert c.data(MSG)[0] == 452
        admin('PATCH', '/'+added, {'quota_bytes': 4096})
        with SecureLMTP('127.0.0.1', ports['LMTP'], timeout=5) as c:
            c.ehlo_or_helo_if_needed()
            assert c.mail(USER)[0] == c.rcpt(alias)[0] == c.rcpt(added)[0] == 250
            assert c.data(MSG)[0] == c.getreply()[0] == 250
        details = admin('GET','/details')[-1]
        assert details['used_bytes'] == len(MSG) and details['aliases'] == [alias], details
        admin('PUT',alias_path,{'alias':alias,'active':False},204)
        with SecureLMTP('127.0.0.1', ports['LMTP'], timeout=5) as c:
            c.ehlo_or_helo_if_needed()
            assert c.mail(USER)[0] == 250 and c.rcpt(alias)[0] == 550
        admin('PUT',alias_path,{'alias':alias,'active':True},204)
        added_uid = check_inbox(added)
        with imaplib.IMAP4_SSL('127.0.0.1', ports['IMAPS'], ssl_context=tls, timeout=6) as other_imap, \
             smtplib.SMTP_SSL('127.0.0.1', ports['SMTPS'], context=tls, timeout=6) as other_smtp:
            other_imap.login(USER, PASS)
            other_smtp.login(USER, PASS)
            for old, change in [(PASS, 'password'), (updated, 'disable')]:
                imap = imaplib.IMAP4_SSL('127.0.0.1', ports['IMAPS'], ssl_context=tls, timeout=6)
                if change == 'password':
                    imap.login(added, old)
                else:
                    imap.authenticate('PLAIN', lambda _: (f'\0{added}\0{old}').encode())
                assert imap.select('INBOX')[0] == 'OK'
                client = smtplib.SMTP_SSL('127.0.0.1', ports['SMTPS'], context=tls, timeout=6)
                submit = smtplib.SMTP('127.0.0.1', ports['SUBMISSION'], timeout=6)
                submit.starttls(context=tls)
                client.login(added, old)
                submit.login(added, old)
                if change == 'password':
                    admin('PUT', '/'+added+'/password', {'password': updated}, 204)
                else:
                    admin('PATCH', '/'+added, {'enabled': False})
                for conn in [imap, client, submit]:
                    try:
                        conn.noop()
                    except (imaplib.IMAP4.abort, smtplib.SMTPServerDisconnected, ConnectionError, ssl.SSLError):
                        pass
                    else:
                        raise AssertionError('session survived '+change)
                client.close(); submit.close(); imap.shutdown()
                assert other_imap.noop()[0] == 'OK' and other_smtp.noop()[0] == 250
                if change == 'password':
                    login_denied(added, PASS)
                    assert check_inbox(added, updated) == added_uid
        print('PASS targeted IMAP LOGIN/PLAIN and SMTP 465/587 session revocation')
        login_denied(added, updated)
        with SecureLMTP('127.0.0.1', ports['LMTP'], timeout=5) as c:
            c.ehlo_or_helo_if_needed()
            assert c.mail('outside@example.net')[0] == 250
            assert c.rcpt('unknown@example.test')[0] == 550
            assert c.rcpt(added)[0] == 550 and c.rcpt(alias)[0] == 550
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
        org_test()
    finally:
        stop(proc)
    subprocess.run([binary,'backup',archive], env=env, check=True)
    env['PM_DATA'] = str(Path(temp)/'restored')
    subprocess.run([binary,'restore',archive], env=env, check=True)
    proc = start()
    try:
        admin('GET',status=401)
        cookie = authenticate()
        conn = http.client.HTTPSConnection('127.0.0.1',ports['ADMIN_ADDR'],context=tls,timeout=5)
        conn.request('GET','/api/v2/org',headers={'Cookie':cookie})
        org = json.loads(conn.getresponse().read())
        conn.close()
        assert org['Name']=='Example' and org['Boxes'][1]['Owner']==3 and org['Boxes'][0]['Readers']==[3]
        assert check_inbox(USER) == original
        check_inbox(OTHER)
        assert admin('GET')[-1] == {'address': added, 'enabled': False, 'quota_bytes': 4096}
        login_denied(added, updated)
        restored = admin('GET','/details')[-1]
        assert restored['aliases'] == [alias] and restored['used_bytes'] == len(MSG)
        admin('PATCH', '/'+added, {'enabled': True})
        history = admin('GET','/audit')
        assert updated not in json.dumps(history)
        assert [x['Action'] for x in history if x['Address']==added] == ['enable','disable','password','alias_add','alias_remove','quota','alias_add','create']
        with SecureLMTP('127.0.0.1',ports['LMTP'],timeout=5) as c:
            c.ehlo_or_helo_if_needed()
            assert c.mail(USER)[0] == c.rcpt(alias)[0] == 250
        print('PASS quota accounting, receive-only aliases, audit and restore')
        assert check_inbox(added, updated) == added_uid
    finally:
        stop(proc)
    print('PASS: offline backup and restore, HTTPS administration, quota, password, disable/enable, LMTP, IMAP persistence, SMTP authentication and rejection paths')
