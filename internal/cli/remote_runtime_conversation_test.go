//go:build !windows

package cli

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openclaw/crabbox/internal/runtimeartifact"
)

func TestNativeConversationHandshakeAndCommands(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python protocol peer unavailable")
	}
	for _, mode := range []string{"valid", "duplex", "wrong architecture", "wrong path", "unknown identity field", "lost result", "stderr"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CONVERSATION_MODE", mode)
			writeExecutable(t, filepath.Join(dir, "ssh"), "#!"+python+` 
import sys,os,json,struct,subprocess
mode=os.environ['CONVERSATION_MODE']
if mode=='stderr':
 sys.stderr.write('secret-user@fixture.invalid: Connection refused\n')
 sys.stderr.flush()
 sys.exit(255)
def send(kind,meta,data=b''):
 h=json.dumps(dict(version=1,kind=kind,size=len(data),meta=meta)).encode()
 sys.stdout.buffer.write(b'CBXR'+struct.pack('>I',len(h))+h+data);sys.stdout.buffer.flush()
hello=dict(protocol='CBX-REMOTE-1',os='linux',arch='amd64',runnable=True,path='/cache/crabbox-runtime-fixture/crabbox')
if mode=='wrong architecture':hello['arch']='arm64'
if mode=='wrong path':hello['path']='/other/crabbox'
if mode=='unknown identity field':hello['extra']=True
send('hello',hello)
while True:
 prefix=sys.stdin.buffer.read(8)
 if len(prefix)!=8:break
 h=json.loads(sys.stdin.buffer.read(struct.unpack('>I',prefix[4:])[0]))
 if mode=='duplex':
  sys.stdin.buffer.read(h['meta']['commandBytes']);remaining=h['size']-h['meta']['commandBytes']
  while remaining:
   data=sys.stdin.buffer.read(min(16384,remaining));remaining-=len(data);send('file',dict(sequence=h['meta']['sequence'],stream='stdout'),data)
  send('result',dict(sequence=h['meta']['sequence'],code=0));continue
 data=sys.stdin.buffer.read(h['size']);req=h['meta'];n=req['commandBytes']
 if mode=='lost result':sys.exit(0)
 p=subprocess.run(['/bin/sh','-c',data[:n].decode()],input=data[n:],capture_output=True)
 for stream,value in [('stdout',p.stdout),('stderr',p.stderr)]:
  if value:send('file',dict(sequence=req['sequence'],stream=stream),value)
 send('result',dict(sequence=req['sequence'],code=p.returncode))
`)
			target := SSHTarget{Host: "fixture.invalid", Port: "22", TargetOS: targetLinux}
			if mode == "stderr" {
				target.User = "secret-user"
				target.AuthSecret = true
			}
			r := &remoteNativeRuntime{target: target, nonce: "fixture", identity: runtimeartifact.Identity{Target: runtimeartifact.Target{OS: "linux", Arch: "amd64"}}}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			s, err := startNativeConversation(ctx, r, "fixture")
			if mode == "stderr" {
				if err == nil || !strings.Contains(err.Error(), "Connection refused") || strings.Contains(err.Error(), "secret-user") {
					t.Fatalf("ssh diagnostic: %v", err)
				}
				t.Log(err)
				return
			}
			if mode != "valid" && mode != "lost result" && mode != "duplex" {
				if err == nil {
					_ = s.Close()
					t.Fatal("invalid identity accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if mode == "duplex" {
				payload := strings.Repeat("binary\x00input", 1<<18)
				output := newSynchronizedBuffer(0)
				err := s.call(ctx, "fixture", strings.NewReader(payload), int64(len(payload)), false, &output, io.Discard)
				if err != nil || output.String() != payload {
					t.Fatalf("duplex input/output: %v, got %d bytes", err, len(output.String()))
				}
				return
			}
			ctx = context.WithValue(ctx, nativeConversationKey{}, s)
			output := newSynchronizedBuffer(0)
			if mode == "valid" {
				refused := sshTransportPreparation{command: "printf unexpected", beforeDispatch: &sshBeforeDispatch{admit: func(context.Context) (func(), func(), error) {
					if s.mu.TryLock() {
						s.mu.Unlock()
						t.Fatal("guard ran before waiting for the conversation")
					}
					return nil, nil, Exit(7, "lease expired")
				}}}
				_, err := refused.runOnce(ctx, target, "1", "1", &output, io.Discard, false)
				if err == nil || output.String() != "" || refused.dispatched || refused.retirementUnconfirmed || !s.usable() {
					t.Fatalf("refused workload dispatched or damaged conversation: %v", err)
				}
			}
			transport := sshTransportPreparation{command: "cat; printf diagnostic >&2; exit 7", direct: strings.NewReader("binary\x00input")}
			_, err = transport.runOnce(ctx, target, "1", "1", &output, io.Discard, false)
			if mode == "lost result" {
				if err == nil || !transport.retirementUnconfirmed || s.usable() {
					t.Fatalf("lost result: %v", err)
				}
				return
			}
			if exitCode(err) != 7 || output.String() != "binary\x00input" {
				t.Fatalf("command: %v %q", err, output.String())
			}
			if code, err := runSSHStreamResult(ctx, target, "exit 23", io.Discard, io.Discard); code != 23 || err == nil {
				t.Fatalf("stream result: %d %v", code, err)
			}
			output = newSynchronizedBuffer(0)
			if err := s.call(ctx, "printf second", nil, 0, false, &output, io.Discard); err != nil || output.String() != "second" {
				t.Fatalf("second: %v %q", err, output.String())
			}
		})
	}
}
