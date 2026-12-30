"""Run ONLY in a disposable container with a dedicated /data tmpfs."""
import hashlib
import imaplib
import os
from pathlib import Path
import secrets
import smtplib
import ssl
import subprocess
import time

root = Path('/data')
assert any(line.split()[1:3] == ['/data','tmpfs'] for line in open('/proc/mounts'))
assert not list(root.iterdir())
os.environ.update(PM_DATA='/data', PM_MODE='direct', PM_IMAPS='127.0.0.1:1993')
binary = '/test/v2'
addr = 'fault@example.test'
password = secrets.token_hex(16)
(root/'tls').mkdir()
subprocess.run(['openssl','req','-x509','-newkey','rsa:2048','-nodes','-days','1','-keyout','/data/tls/privkey.pem','-out','/data/tls/fullchain.pem','-subj','/CN=localhost','-addext','subjectAltName=IP:127.0.0.1'],check=True,stderr=subprocess.DEVNULL)
tls = ssl.create_default_context(cafile='/data/tls/fullchain.pem')
subprocess.run([binary,'mailbox-set',addr],input=password.encode(),check=True)

class Peer(smtplib.LMTP):
    def _get_socket(self, host, port, timeout):
        return tls.wrap_socket(super()._get_socket(host,port,timeout),server_hostname=host)

def start():
    p=subprocess.Popen([binary,'serve'])
    for _ in range(120):
        if p.poll() is not None: raise RuntimeError('early exit')
        try:
            with Peer('127.0.0.1',10024,timeout=3): return p
        except ConnectionRefusedError: time.sleep(.1)
    raise TimeoutError('startup')

def begin(tag):
    c=Peer('127.0.0.1',10024,timeout=120)
    c.ehlo_or_helo_if_needed()
    key=hashlib.sha256(tag.encode()).hexdigest()
    assert c.mail('outside@example.test',['ENVID=rm1-'+key])[0]==250
    assert c.rcpt(addr)[0]==250
    assert c.docmd('DATA')[0]==354
    return c

def payload(tag,size):
    header=f'From: outside@example.test\r\nSubject: {tag}\r\n\r\n'.encode()
    yield header
    chunk=(b'x'*766+b'\r\n')*1024
    rest=size-len(header)-2
    while rest:
        block=chunk[:rest]
        yield block
        rest-=len(block)
    yield b'\r\n'

def deliver(tag,size,expected=250):
    c=begin(tag)
    digest=hashlib.sha256()
    for block in payload(tag,size):
        c.send(block)
        digest.update(block)
    c.send(b'.\r\n')
    reply=c.getreply()
    c.close()
    assert reply[0]==expected,reply
    return digest.digest()

def check(total):
    c=imaplib.IMAP4_SSL('127.0.0.1',1993,ssl_context=tls,timeout=60)
    assert c.login(addr,password)[0]=='OK'
    assert c.select('INBOX',readonly=True)==('OK',[str(total).encode()])
    return c

p=start()
deliver('saved',2048)
c=begin('partial')
c.send((b'y'*510+b'\r\n')*128)
for _ in range(50):
    if list(root.glob('.delivery-*')): break
    time.sleep(.05)
assert list(root.glob('.delivery-*'))
p.kill();p.wait();c.close()
p=start()
assert not list(root.glob('.delivery-*'))
deliver('saved',2048)
with check(1) as c:
    assert c.fetch('1','(BODY.PEEK[])')[1][0][1]==b''.join(payload('saved',2048))
print('PASS SIGKILL: committed mail + receipt survived, interrupted spool removed',flush=True)
# Leave only a few pages for the incoming temporary file. The volume is a
# size-limited disposable tmpfs, never the host or a real mailbox directory.
with open('/data/fill','wb') as f:
    st=os.statvfs('/data')
    os.posix_fallocate(f.fileno(),0,st.f_bavail*st.f_frsize-32768)
    deliver('disk',1024*1024,451)
os.unlink('/data/fill')
with check(1): pass
deliver('disk',1024*1024)
with check(2): pass
print('PASS ENOSPC: 451, no visible partial, same ID retried',flush=True)
limit=150*1024*1024
expected=deliver('limit',limit)
deliver('oversize',limit+1,552)
with check(3) as c:
    out=hashlib.sha256()
    for offset in range(0,limit,2**20):
        data=c.fetch('3',f'(BODY.PEEK[]<{offset}.1048576>)')[1][0][1]
        assert len(data)==2**20
        out.update(data)
    assert out.digest()==expected
assert not list(root.glob('.delivery-*'))
print('PASS 150 MiB byte-for-byte IMAP readback; +1 byte rejected; '+next(l.strip() for l in open(f'/proc/{p.pid}/status') if l.startswith('VmHWM:')),flush=True)
p.terminate();assert p.wait(timeout=12)==0
