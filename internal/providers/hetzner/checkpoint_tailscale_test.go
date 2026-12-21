package hetzner

import (
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strings"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
	"gopkg.in/yaml.v3"
)

func TestHetznerCheckpointTailscaleUserData(t *testing.T) {
	const (
		instanceFile = "/etc/crabbox/hetzner-tailscale-instance"
		guard        = "/usr/bin/grep -Fqx -f " + instanceFile + " /sys/class/dmi/id/product_serial"
		reset        = "rm -rf -- /var/lib/tailscale"
	)
	for _, tc := range []struct {
		name      string
		fork      bool
		tailscale bool
	}{
		{name: "fresh lease"},
		{name: "enrolled source", tailscale: true},
		{name: "fork reenrolls", fork: true, tailscale: true},
		{name: "fork without enrollment", fork: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CRABBOX_TAILSCALE_INSTALL_MODE", "pinned")
			cfg := core.Config{Provider: providerName, TargetOS: core.TargetLinux, SSHUser: "crabbox", WorkRoot: "/work"}
			if tc.tailscale {
				cfg.Tailscale = core.TailscaleConfig{
					Enabled: true, AuthKey: "fixture-auth-key", HostnameTemplate: "example-{slug}",
				}
			}
			if tc.fork {
				record := core.NativeCheckpointForkRecord{
					Kind: core.CheckpointKindHetzner, ImageID: "99", Region: "fsn1",
					Direct: true, Architecture: "x86", Metadata: checkpointMetadata(),
				}
				if err := (Provider{}).ApplyNativeCheckpointForkConfig(core.NativeCheckpointForkRequest{Config: &cfg, Record: record}); err != nil {
					t.Fatal(err)
				}
			}

			userData := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/servers" {
					t.Errorf("unexpected API request %s %s", r.Method, r.URL.Path)
				}
				var body struct {
					Image    string `json:"image"`
					UserData string `json:"user_data"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if tc.fork && body.Image != "99" {
					t.Errorf("fork boot image = %q, want snapshot 99", body.Image)
				}
				userData <- body.UserData
				_, _ = io.WriteString(w, `{"server":{"id":123}}`)
			}))
			defer server.Close()
			client := core.HetznerClient{BaseURL: server.URL, Client: server.Client(), Token: "fixture"}
			if _, err := client.CreateServer(t.Context(), cfg, "ssh-ed25519 fixture", "cbx_abcdef123456", "example", false); err != nil {
				t.Fatal(err)
			}
			var config struct {
				Bootcmd    []string `yaml:"bootcmd"`
				Runcmd     []string `yaml:"runcmd"`
				WriteFiles []struct {
					Path    string `yaml:"path"`
					Content string `yaml:"content"`
				} `yaml:"write_files"`
			}
			if err := yaml.Unmarshal([]byte(decodeHetznerCloudConfig(t, <-userData)), &config); err != nil {
				t.Fatal(err)
			}
			early := strings.Join(config.Bootcmd, "\n")
			final := strings.Join(config.Runcmd, "\n")
			hasGuard := strings.Contains(early, "/etc/systemd/system/tailscaled.service.d") &&
				strings.Contains(early, "After=cloud-init.service cloud-init-network.service") &&
				strings.Contains(early, "ExecCondition="+guard)
			if hasGuard != (tc.tailscale || tc.fork) {
				t.Errorf("boot installs the ordered instance guard = %t, want %t", hasGuard, tc.tailscale || tc.fork)
			}
			writeForkEnv := strings.Index(early, `printf '%s\n' 'FLAGS=' > /etc/crabbox/hetzner-tailscale-fork.env`)
			loadForkEnv := strings.Index(early, "EnvironmentFile=/etc/crabbox/hetzner-tailscale-fork.env")
			if (writeForkEnv >= 0 || loadForkEnv >= 0) != tc.fork {
				t.Errorf("boot overrides the inherited packaged daemon flags = %t, want %t", writeForkEnv >= 0 || loadForkEnv >= 0, tc.fork)
			}
			checkSource := strings.Index(early, `[ -z "$source_id" ] || [ "$bound_id" != "$source_id" ]`)
			saveInstance := strings.Index(early, `mv -f -- "$instance_file.tmp" "$instance_file"`)
			if (tc.tailscale || tc.fork) && (checkSource < 0 || saveInstance <= checkSource) {
				t.Error("bootcmd must reject a foreign binding before publishing the new instance ID")
			}
			if tc.fork {
				sameInstance := strings.Index(early, `= "$instance_id" ]; then`)
				reload := strings.Index(early, "mv -f -- \"$dropin.tmp\" \"$dropin\"\nsystemctl daemon-reload")
				resetState := strings.Index(early, reset)
				if !strings.Contains(early, "source_id='42'") || sameInstance < 0 || resetState <= checkSource || saveInstance <= resetState {
					t.Error("bootcmd must skip a reset on the same instance and publish the new instance ID only after clearing the copied state")
				}
				if stopDaemon := strings.Index(early, "systemctl stop tailscaled.service"); stopDaemon <= reload || resetState <= stopDaemon {
					t.Error("bootcmd must stop an inherited tailscaled before removing its copied state")
				}
				if writeForkEnv < 0 || loadForkEnv <= writeForkEnv || reload <= loadForkEnv || saveInstance <= reload {
					t.Error("bootcmd must install and load an empty FLAGS override before publishing the new instance ID")
				}
				var bootstrap string
				for _, file := range config.WriteFiles {
					if file.Path == "/usr/local/lib/crabbox-bootstrap.sh" {
						bootstrap = file.Content
					}
				}
				if !strings.Contains(bootstrap, guard) {
					t.Error("bootstrap must check the instance binding before enrollment or marking the fork ready")
				}
			} else {
				if strings.Contains(early, reset) {
					t.Error("ordinary lease creation must preserve Tailscale state")
				}
				if tc.tailscale && !strings.Contains(early, "source_id=''") {
					t.Error("ordinary lease boot commands must not adopt a foreign binding")
				}
			}
			if count := strings.Count(final, "tailscale up "); tc.tailscale {
				if count != 1 || !strings.Contains(final, "fixture-auth-key") || !strings.Contains(final, "--hostname='example-example'") {
					t.Error("cloud-final must enroll once with the new lease's key and hostname")
				}
			} else if count != 0 {
				t.Error("cloud-final must leave Tailscale unenrolled when disabled")
			}
		})
	}
}

func decodeHetznerCloudConfig(t *testing.T, data string) string {
	t.Helper()
	if strings.HasPrefix(data, "#cloud-config\n") {
		return data
	}
	message, err := mail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	reader, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, message.Body))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(decoded)
}
