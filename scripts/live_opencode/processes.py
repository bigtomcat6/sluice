"""Own only the process groups created here; output never goes to logs."""
import os
import signal
import subprocess
import threading
import time
from .contract import LiveError

class OwnedProcess:
    def __init__(self,argv,cwd,env,deadline,on_stdout=None):
        self.argv=argv;self.cwd=cwd;self.env=env;self.deadline=deadline;self.callback=on_stdout
        self.process=None;self.output=bytearray();self.total=0;self.error=None;self.lock=threading.Lock();self.threads=[]
    def start(self):
        self.process=subprocess.Popen(self.argv,cwd=self.cwd,env=self.env,stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.PIPE,start_new_session=True)
        def read(pipe,is_stdout):
            try:
                while True:
                    b=pipe.read1(16384)
                    if not b: break
                    with self.lock:
                        self.total+=len(b)
                        if self.total>8*1024*1024: raise LiveError('cli_output_limit')
                        if is_stdout and not self.callback: self.output.extend(b)
                    if is_stdout and self.callback: self.callback(b)
            except Exception: self.error='process_output_invalid'
            finally: pipe.close()
        for pipe,flag in ((self.process.stdout,True),(self.process.stderr,False)):
            t=threading.Thread(target=read,args=(pipe,flag),daemon=True);t.start();self.threads.append(t)
        return self
    def collect(self):
        while self.process.poll() is None:
            if self.error: raise LiveError(self.error)
            if time.monotonic()>=self.deadline: raise LiveError('process_deadline')
            time.sleep(.02)
        for t in self.threads: t.join(max(0,self.deadline-time.monotonic()))
        if self.error: raise LiveError(self.error)
        if any(t.is_alive() for t in self.threads): raise LiveError('process_pipe_not_closed')
        return self.process.returncode
    def alive_group(self):
        if not self.process: return False
        self.process.poll()
        try: os.killpg(self.process.pid,0);return True
        except ProcessLookupError: return False
        except PermissionError as error:
            # Darwin can deny a group probe while its leader is becoming a zombie.
            # Reap only our child, then prove whether descendants still hold the group.
            try: self.process.wait(timeout=.1)
            except subprocess.TimeoutExpired: raise error
            try: os.killpg(self.process.pid,0);return True
            except ProcessLookupError: return False
    def stop(self,grace_seconds):
        if not self.process: return True
        if self.alive_group():
            try: os.killpg(self.process.pid,signal.SIGTERM)
            except ProcessLookupError: pass
            except PermissionError:
                if self.alive_group(): raise
        until=time.monotonic()+grace_seconds
        while self.alive_group() and time.monotonic()<until: time.sleep(.02)
        if self.alive_group():
            try: os.killpg(self.process.pid,signal.SIGKILL)
            except ProcessLookupError: pass
            except PermissionError:
                if self.alive_group(): raise
        try: self.process.wait(timeout=2)
        except subprocess.TimeoutExpired: return False
        for t in self.threads: t.join(1)
        return not self.alive_group() and not any(t.is_alive() for t in self.threads)
