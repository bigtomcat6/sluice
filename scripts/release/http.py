"""Streaming curl transport; credentials and signed URLs never enter argv/logs."""
from dataclasses import dataclass
import os
from pathlib import Path
import selectors
import subprocess
import tempfile
import time
from urllib.parse import urlsplit,urljoin
from .contract import ReleaseError
from .signing import command,_terminate_owned_group


MAX_STREAM_BYTES=1024*1024*1024
MAX_BUFFER_BYTES=2*1024*1024
MAX_HEADER_BYTES=64*1024
# Redirect bodies are discarded, so they keep their own small cap instead of
# the caller's exact final-payload limit.
MAX_REDIRECT_BYTES=64*1024
REDIRECT_STATUSES=frozenset([301,302,303,307,308])


@dataclass(frozen=True)
class HttpResponse:
    status:int
    headers:dict[str,str]
    body:bytes


def _quoted(value):
    if any(ord(c)<32 or ord(c)==127 for c in value):raise ReleaseError('http_control_character')
    return '"'+value.replace('\\','\\\\').replace('"','\\"')+'"'


def _header_status(headers):
    blocks=headers.replace(b'\r\n',b'\n').split(b'\n\n')
    block=next((b for b in reversed(blocks) if b.startswith(b'HTTP/')),b'')
    line=block.split(b'\n',1)[0].split()
    if len(line)>1 and len(line[1])==3 and line[1].isdigit():return int(line[1])
    return None


def _bounded_curl(args,config,target,limit,timeout):
    if len(config)>65536 or timeout<=0:raise ReleaseError('http_transport_error')
    # A dedicated body pipe preserves --write-out and --dump-header on old
    # curl, whose --max-filesize only checks known lengths before transfer.
    read_fd,write_fd=os.pipe()
    header_path=Path(args[args.index('--dump-header')+1])
    try:
        args[args.index('--output')+1]='/dev/fd/'+str(write_fd)
        # curl must tolerate a redirect body larger than the pinned final size;
        # _bounded_curl applies the exact final cap once the status is known.
        args[args.index('--max-filesize')+1]=str(max(limit,MAX_REDIRECT_BYTES))
        deadline=time.monotonic()+timeout
        with target.open('wb') as output,selectors.DefaultSelector() as select,subprocess.Popen(
                [*args,'--no-buffer'],stdin=subprocess.PIPE,stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL,pass_fds=(write_fd,),start_new_session=True) as process:
            try:
                os.close(write_fd);write_fd=None
                for stream,event in [(read_fd,selectors.EVENT_READ),(process.stdout,selectors.EVENT_READ),
                                     (process.stdin,selectors.EVENT_WRITE)]:
                    os.set_blocking(select.register(stream,event).fd,False)
                offset=0;left=limit;status=bytearray();classified=False
                while select.get_map():
                    remaining=deadline-time.monotonic()
                    if remaining<=0:raise ReleaseError('http_transport_error')
                    for key,event in select.select(remaining):
                        if event & selectors.EVENT_WRITE:
                            offset+=os.write(key.fd,config[offset:offset+8192])
                            if offset==len(config):select.unregister(key.fileobj);key.fileobj.close()
                            continue
                        body=key.fd==read_fd
                        if body and not classified:
                            # HTTP sends the status before the body, so this
                            # decides between the redirect cap and the exact
                            # caller-pinned final cap before any byte is kept.
                            # A redirect, an interim 1xx or an unreadable
                            # status keeps the tolerant cap; later checks are
                            # strict about the final payload.
                            try:headers=header_path.read_bytes()
                            except OSError:headers=b''
                            if len(headers)>MAX_HEADER_BYTES:raise ReleaseError('http_headers_too_large')
                            code=_header_status(headers)
                            if code is not None and code>=200 and code not in REDIRECT_STATUSES:left=limit
                            else:left=max(limit,MAX_REDIRECT_BYTES)
                            classified=True
                        chunk=os.read(key.fd,min(left+1,65536) if body else 4-len(status))
                        if not chunk:select.unregister(key.fileobj);continue
                        if body:
                            if len(chunk)>left:raise ReleaseError('http_response_too_large')
                            output.write(chunk);left-=len(chunk)
                        else:
                            status.extend(chunk)
                            if len(status)>3:raise ReleaseError('http_status_invalid')
                code=process.wait(timeout=max(0,deadline-time.monotonic()))
                if code==63:raise ReleaseError('http_response_too_large')
                if code:raise ReleaseError('http_transport_error')
                return status
            finally:
                if process.returncode is None:_terminate_owned_group(process)
    finally:
        os.close(read_fd)
        if write_fd is not None:os.close(write_fd)


class CurlTransport:
    def __init__(self,work:Path,*,allow_http_loopback=False,deadline=None):
        self.work=work;self.allow_http_loopback=allow_http_loopback
        self.clock=time.monotonic;self.deadline=deadline
        work.mkdir(parents=True,exist_ok=True,mode=0o700)

    def set_deadline(self,clock,deadline):
        self.clock=clock;self.deadline=deadline

    def _remaining(self):
        remaining=float('inf') if self.deadline is None else self.deadline-self.clock()
        if remaining<=0:raise ReleaseError('http_deadline_exceeded')
        return remaining

    def _origin(self,url):
        value=urlsplit(url)
        if value.username or value.password or value.fragment:raise ReleaseError('http_url_invalid')
        if value.scheme!='https' and not (self.allow_http_loopback and value.scheme=='http' and value.hostname=='127.0.0.1'):
            raise ReleaseError('http_https_required')
        return value.scheme,value.hostname,value.port or (443 if value.scheme=='https' else 80)

    def request(self,method,url,*,headers,body=None,upload_path=None,download_path=None,max_bytes=None):
        self._remaining()
        if method not in ['GET','HEAD','POST','PATCH','PUT','DELETE']:raise ReleaseError('http_method_invalid')
        if body is not None and upload_path is not None:raise ReleaseError('http_conflicting_body')
        self._origin(url);_quoted(url)
        limit=MAX_STREAM_BYTES if download_path is not None else MAX_BUFFER_BYTES
        if max_bytes is not None:
            if type(max_bytes) is not int or max_bytes<=0 or max_bytes>limit:raise ReleaseError('http_limit_invalid')
            limit=max_bytes
        headers=dict(headers)
        for key,value in headers.items():
            if not key or any(c not in 'abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-' for c in key):raise ReleaseError('http_header_invalid')
            _quoted(value)
        owned=False;success=False
        if download_path is not None:
            try:fd=os.open(download_path,os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600);os.close(fd);owned=True
            except OSError:raise ReleaseError('http_download_exists_or_unwritable') from None
        try:
            with tempfile.TemporaryDirectory(prefix='http-',dir=self.work) as temporary:
                root=Path(temporary);response=root/'response';header_file=root/'headers'
                payload=upload_path
                if body is not None:
                    if len(body)>2*1024*1024:raise ReleaseError('http_request_too_large')
                    payload=root/'request';payload.write_bytes(body)
                target=Path(download_path) if download_path is not None else response
                for _ in range(6):
                    remaining=self._remaining()
                    origin=self._origin(url)
                    config='url = '+_quoted(url)+'\n'+''.join('header = '+_quoted(k+': '+v)+'\n' for k,v in headers.items())
                    args=['/usr/bin/curl','-q','--config','-','--silent','--show-error','--globoff','--connect-timeout',str(min(15,remaining)),'--max-time',str(min(180 if (payload or download_path) else 60,remaining)),'--request',method,'--proto','=https,http' if self.allow_http_loopback else '=https','--dump-header',header_file,'--output',target,'--write-out','%{http_code}','--max-filesize',str(limit)]
                    if self.allow_http_loopback and origin[1]=='127.0.0.1':args+=['--noproxy','127.0.0.1']
                    if payload is not None:args+=['--upload-file',payload]
                    timeout=min(185 if (payload or download_path) else 65,remaining)
                    if max_bytes is None:
                        try:status_bytes=command(args,input=config.encode(),timeout=timeout,max_output=65536).stdout
                        except ReleaseError:raise ReleaseError('http_transport_error') from None
                    else:
                        try:status_bytes=_bounded_curl(args,config.encode(),target,limit,timeout)
                        except (OSError,subprocess.TimeoutExpired):raise ReleaseError('http_transport_error') from None
                    self._remaining()
                    try:status=int(status_bytes)
                    except ValueError:raise ReleaseError('http_status_invalid') from None
                    if header_file.stat().st_size>MAX_HEADER_BYTES:raise ReleaseError('http_headers_too_large')
                    blocks=header_file.read_bytes().replace(b'\r\n',b'\n').split(b'\n\n')
                    block=next((b for b in reversed(blocks) if b.startswith(b'HTTP/')),b'')
                    received={}
                    for line in block.split(b'\n')[1:]:
                        if b':' in line:
                            key,value=line.split(b':',1);received[key.decode('ascii').lower()]=value.decode('latin1').strip()
                    if status in REDIRECT_STATUSES:
                        if method not in ['GET','HEAD']:raise ReleaseError('http_write_redirect_refused')
                        if target.stat().st_size>MAX_REDIRECT_BYTES:raise ReleaseError('http_response_too_large')
                        location=received.get('location')
                        if not location:raise ReleaseError('http_redirect_invalid')
                        next_url=urljoin(url,location);next_origin=self._origin(next_url)
                        if next_origin!=origin:headers={k:v for k,v in headers.items() if k.lower() not in ['authorization','cookie','proxy-authorization']}
                        url=next_url;continue
                    if target.stat().st_size>limit:raise ReleaseError('http_response_too_large')
                    if download_path is not None and 200<=status<300:
                        success=True;return HttpResponse(status,received,b'')
                    # Status/error bodies are buffered, so they keep the small cap
                    # even when the caller pinned a larger streamed limit.
                    body_limit=min(limit,MAX_BUFFER_BYTES)
                    if target.stat().st_size>body_limit:raise ReleaseError('http_response_too_large')
                    with target.open('rb') as stream:body=stream.read(body_limit+1)
                    if len(body)>body_limit:raise ReleaseError('http_response_too_large')
                    return HttpResponse(status,received,body)
                raise ReleaseError('http_redirect_limit')
        finally:
            if owned and not success:Path(download_path).unlink(missing_ok=True)
