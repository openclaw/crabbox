import datetime, http.server, json, os, re, subprocess, sys, tempfile, threading, time
from pathlib import Path
binary=str(Path(sys.argv[1]).resolve()); scenario=sys.argv[2]; want=int(sys.argv[3]); workload=int(sys.argv[4]) if len(sys.argv)>4 else 0
fixture=Path('internal/cli/run_test.go').read_text().split('func installWorkspaceOwnerAwareSSH',1)[1].split('wrapper := '+chr(96),1)[1].split(chr(96),1)[0].replace('/usr/bin/ssh "$@"','/usr/bin/ssh -F /dev/null "$@"')
with tempfile.TemporaryDirectory() as home:
 d=Path(home); work=d/'work'; work.mkdir(); ssh=d/'ssh'; ssh.write_text(fixture); ssh.chmod(0o700)
 shim=d/'ssh-command'; shim.write_text('#!/bin/sh\ncase "$1" in *receipt-probe-once*) exec "$HOME/receipt-probe-once";; esac\nexit 0\n'); shim.chmod(0o700)
 probe=d/'receipt-probe-once'; probe.write_text('#!/bin/sh\necho ran >> "$HOME/count"\necho fixture-command\nexit '+str(workload)+'\n'); probe.chmod(0o700)
 state={}; body=None; committed=None; posts=[]; gets=[]; forced=False
 class Coordinator(http.server.BaseHTTPRequestHandler):
  def log_message(self,*args): pass
  def route(self):
   global body,committed
   path=self.path.split('?')[0]; raw=self.rfile.read(int(self.headers.get('Content-Length',0))); val=json.loads(raw) if raw else {}; code=200; headers={}; res={}; log=None
   if path=='/v1/control': code=404
   elif path.startswith('/v1/leases/'+lease['id']): res={'lease':lease}
   elif path=='/v1/whoami': res={k:lease[k] for k in ['owner','org']}
   elif path.startswith('/v1/runs/'):
    runid=path.split('/')[3]; tail=path.split('/')[4:]; tail=tail[0] if tail else ''
    if self.command=='PUT':
     state.update({k:lease[k] for k in ['owner','org','provider','slug']}); state.update(id=runid,leaseID=lease['id'],startedAt=datetime.datetime.now(datetime.timezone.utc).isoformat(),state='running',phase='starting',command=val['command']); res={'run':state}
    elif tail=='finish' or tail=='receipt':
     if tail=='finish':
      posts.append(time.monotonic()); assert body is None or body==raw; body=raw
     else: gets.append(time.monotonic())
     if tail=='finish' and scenario=='lost-ack':
      committed=val['receipt']; state.update(exitCode=val['exitCode'],endedAt=committed['ended_at'],syncMs=val['syncMs'],commandMs=val['commandMs'],logTruncated=val['logTruncated'],state='failed' if workload else 'passed')
     if not forced and (scenario in ('down','lost-ack') or (scenario=='transient' and time.monotonic()-posts[0]<5)):
      code=503; headers={'Retry-After':'5'}; res={'error':'coordinator_overloaded','retryable':True}
     elif tail=='finish':
      committed=val['receipt']; state.update(exitCode=val['exitCode'],endedAt=committed['ended_at'],syncMs=val['syncMs'],commandMs=val['commandMs'],logTruncated=val['logTruncated'],state='failed' if workload else 'passed'); res={'run':state}
     elif committed: res={'receipt':committed}
     else: code=404
    elif tail=='events': res={'event':{'runID':runid,'seq':1,'type':'run.event'}}
    elif tail=='logs': log=''.join(json.loads(body)['logChunks']).encode()
    elif not tail: res={'run':state}
    else: code=404
   else: code=404
   self.send_response(code); [self.send_header(k,v) for k,v in headers.items()]; self.end_headers(); self.wfile.write(log if log is not None else json.dumps(res).encode())
  do_GET=do_PUT=do_POST=route
 server=http.server.ThreadingHTTPServer(('127.0.0.1',0),Coordinator); port=server.server_address[1]; url='http://127.0.0.1:'+str(port)
 lease=dict(id='cbx_abcdef123456',slug='test-finish',provider='aws',serverType='test',state='active',owner='alice@example.test',org='example-org',host='127.0.0.1',sshUser='fixture',sshPort=str(port),workRoot=home+'/remote'); lease['class']='standard'
 threading.Thread(target=server.serve_forever,daemon=True).start(); env=dict(HOME=home,PATH=home+':/usr/bin:/bin',XDG_CONFIG_HOME=home+'/config',XDG_STATE_HOME=home+'/state',XDG_CACHE_HOME=home+'/cache',CRABBOX_CONFIG=home+'/none.yaml',CRABBOX_OWNER=lease['owner'],CRABBOX_ORG=lease['org'],CRABBOX_COORDINATOR=url,CRABBOX_COORDINATOR_TOKEN='loopback-test-only'); env.update({k:os.environ[k] for k in ['TMPDIR','TMP','TEMP'] if k in os.environ})
 def run(*args): return subprocess.run([binary,*args],env=env,cwd=work,capture_output=True,text=True,timeout=90)
 cp=run('run','--provider','aws','--id',lease['id'],'--no-sync','--stop-after','never','--','receipt-probe-once'); count=d/'count'; observed=count.read_text().count('ran') if count.is_file() else 0
 print('scenario=%s cli=%d workload=%s executions=%d post_offsets=%s receipt_GETs=%d persisted=%s'%(scenario,cp.returncode,json.loads(body)['exitCode'] if body else 'unknown',observed,[round(t-posts[0],3) for t in posts],len(gets),committed is not None),flush=True)
 if cp.returncode!=want or observed!=1 or body is None or json.loads(body)['exitCode']!=workload: print(cp.stderr[-2500:]); sys.exit(1)
 if committed is None or scenario=='lost-ack':
  pins=re.search(r'pending signed finish: run="([^"]+)" file="([^"]+)" signer=(\S+) finish-sha256=(\S+);',cp.stderr); assert pins and Path(pins[2]).is_file(); assert run('receipt',pins[1]).returncode!=0; forced=True
  recover=run('receipt',pins[1],'--recover',pins[2],'--expected-signer',pins[3],'--expected-finish-sha256',pins[4]); print('pinned_recovery_exit=%d total_executions=%d'%(recover.returncode,count.read_text().count('ran')),flush=True)
  assert recover.returncode==0,recover.stderr; assert json.loads(recover.stdout)['exit_code']==workload
 else:
  verify=run('receipt',state['id'],'--expected-signer',committed['signer']); assert verify.returncode==0,verify.stderr; assert json.loads(verify.stdout)['exit_code']==workload; print('pinned_readback=verified')
 assert count.read_text().count('ran')==1
 server.shutdown(); server.server_close()
