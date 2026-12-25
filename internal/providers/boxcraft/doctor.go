package boxcraft

import (
	"context"
	"os"

	core "github.com/openclaw/crabbox/internal/cli"
)

func (b *backend) Doctor(ctx context.Context, _ core.DoctorRequest) (core.DoctorResult, error) {
	result := core.DoctorResult{Provider: providerName, Status: "ok", Message: "local BoxCraft template clones over loopback SSH; mutation=false"}
	report := func(check string, err error, ready string) bool {
		if err != nil {
			result.Status = "failed"
			result.Checks = append(result.Checks, core.DoctorCheck{Check: check, Status: "failed", Message: err.Error()})
			return false
		}
		result.Checks = append(result.Checks, core.DoctorCheck{Check: check, Status: "ok", Message: ready})
		return true
	}
	if !report("host", b.requireHost(), "Linux x86-64") {
		return result, nil
	}
	report("ssh-key", b.checkSSHKey(), "template private key is present; authorization is verified at acquisition")
	host, err := b.hostReport(ctx)
	if !report("cli", err, "boxcraft-cli answered") {
		return result, nil
	}
	if report("kvm", host.requireKVM(), "KVM is available") {
		report("qemu", b.requireQEMU(ctx, host), "QEMU starts with VNC password authentication and user networking")
	}
	report("template", b.doctorTemplate(ctx), "powered-off template is present")
	result.Checks = append(result.Checks, core.DoctorCheck{Check: "guest", Status: "unchecked", Message: "guest agent, SSH user and tools are verified when a lease is acquired"})
	return result, nil
}

func (b *backend) doctorTemplate(ctx context.Context) error {
	if _, err := os.Stat(b.cfg.BoxCraft.Library); err != nil {
		return core.Exit(2, "BoxCraft library is unavailable: %v", err)
	}
	machines, err := b.machines(ctx)
	if err != nil {
		return err
	}
	return b.checkTemplate(ctx, machines)
}
