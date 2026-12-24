"""Bounded administrative access to the original database through Kubernetes.

Native policy need not admit non-Pod traffic from an auxiliary node-network
container. Keep the inspector unprivileged and use the authenticated API's
port-forward to its original Pod; this never creates a Kubernetes workload.
"""
from contextlib import contextmanager
import json
import os
import re
import selectors
import shutil
import subprocess
import tempfile
import time
from urllib.parse import urlsplit, urlunsplit


class ForwardFailed(ValueError):
    """The forward to the original database failed. failure is one class of
    FAILURES (#1686), read from kubectl's stderr by pattern only; the stderr
    itself is never shown."""
    def __init__(self,message,failure):
        self.failure=failure if failure in FAILURES else 'error'
        super().__init__(message+' ('+self.failure+')')


# kubectl's error classes a forward can end with, and the forward's own.
FAILURES=('forbidden','unauthorized','not-found','timeout','pod-changed','error')


def forward_failure(stderr):
    """The class of a failed port-forward's stderr (bytes): its API error
    reason, never its text."""
    text=(stderr or b'')[:4096].decode('utf-8','replace')
    if re.search(r'\(Forbidden\)|\bis forbidden\b',text):return 'forbidden'
    if re.search(r'\(Unauthorized\)|\bUnauthorized\b',text):return 'unauthorized'
    if re.search(r'\(NotFound\)|\bnot found\b',text):return 'not-found'
    return 'error'


@contextmanager
def original_database(run,kubectl,uri,pod_uid,*,timeout_seconds=120):
    if type(timeout_seconds) is not int or timeout_seconds not in (120,240):
        raise ValueError('Unsupported administrative forwarding lifetime')
    try:
        parsed=urlsplit(uri)
        valid=(parsed.scheme=='postgresql' and parsed.port==5432 and parsed.hostname is not None
            and parsed.username=='ai_sdlc' and bool(parsed.password) and parsed.path=='/ai_sdlc'
            and parsed.query=='sslmode=disable' and not parsed.fragment)
    except ValueError:
        valid=False
    if not valid:raise ValueError('Original administrative database URI required')
    timeout=shutil.which('timeout')
    if timeout is None:raise ValueError('Bounded database observation requires the Linux timeout utility')
    def original():
        raw=run(kubectl+['get','pod','ai-sdlc-postgres-0','-n','ai-sdlc-runtime','-o','json'],capture_output=True,timeout=10).stdout
        if len(raw)>4*1024*1024:raise ValueError('Database Pod observation exceeded bound')
        pod=json.loads(raw);meta=pod.get('metadata',{})
        if (meta.get('uid')!=pod_uid or meta.get('deletionTimestamp')
                or not any(c.get('type')=='Ready' and c.get('status')=='True' for c in pod.get('status',{}).get('conditions',[]))):
            raise ForwardFailed('Original database Pod changed during read-only observation','pod-changed')
    original()
    # timeout bounds the forwarding process even if the supervising installer
    # disappears. Reserve 15s announcement + 2*10s identity reads + 30s inspector
    # + up to 40s component cleanup, with margin before the final liveness check.
    # Neither argv nor output contains a database credential.
    # kubectl's stderr goes to a private temporary file (no pipe to fill), read
    # only to classify a failure (forward_failure).
    errors=tempfile.TemporaryFile()
    try:
        process=subprocess.Popen([timeout,'--kill-after=5s',str(timeout_seconds)+'s',*kubectl,'port-forward',
            '-n','ai-sdlc-runtime','pod/ai-sdlc-postgres-0',':5432','--address','127.0.0.1'],
            stdout=subprocess.PIPE,stderr=errors,bufsize=0)
    except BaseException:
        errors.close()
        raise

    def stopped(message):
        try:process.wait(timeout=2)  # its stderr is complete once it exited
        except subprocess.TimeoutExpired:pass
        errors.seek(0)
        return ForwardFailed(message,forward_failure(errors.read(4096)))
    try:
        end=time.monotonic()+15;received=b'';port=None
        with selectors.DefaultSelector() as selector:
            selector.register(process.stdout,selectors.EVENT_READ)
            while port is None:
                if process.poll() is not None:raise stopped('Original database forwarding stopped')
                remaining=end-time.monotonic()
                if remaining<=0:raise ForwardFailed('Original database forwarding readiness timed out','timeout')
                if not selector.select(min(remaining,.5)):continue
                chunk=os.read(process.stdout.fileno(),1025-len(received))
                if not chunk:raise stopped('Original database forwarding produced no endpoint')
                received+=chunk
                if len(received)>1024:raise ValueError('Database forwarding output exceeded bound')
                for line in received.splitlines():
                    match=re.fullmatch(rb'Forwarding from 127\.0\.0\.1:([0-9]{1,5}) -> 5432',line)
                    if match and 1024<=int(match[1])<=65535:port=int(match[1])
        original()
        if process.poll() is not None:raise stopped('Original database forwarding stopped')
        private=urlunsplit((parsed.scheme,parsed.netloc.rsplit('@',1)[0]+'@127.0.0.1:'+str(port),parsed.path,parsed.query,''))
        yield private,port
        original()
        if process.poll() is not None:raise stopped('Original database forwarding stopped before observation completed')
    finally:
        process.terminate()
        try:process.wait(timeout=5)
        except subprocess.TimeoutExpired:process.kill();process.wait(timeout=5)
        process.stdout.close()
        errors.close()
