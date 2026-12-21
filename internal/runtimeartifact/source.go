package runtimeartifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

type Capability string

const (
	Supervisor Capability = "supervisor"
	Filesystem Capability = "filesystem"
	Egress     Capability = "egress"
)

const EgressProtocol = "CBX-EGRESS-1"

type Source interface {
	Open(context.Context, Target) (*Artifact, error)
}

var _ Source = (*LocalSet)(nil)

func NewFilesystemBytes(ctx context.Context, data []byte, target Target, buildID, protocol string) (*Artifact, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if !validDigest(buildID) || protocol == "" {
		return nil, fmt.Errorf("filesystem source fingerprint and protocol are required")
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("filesystem artifact is empty")
	}
	owned := bytes.Clone(data)
	reader := bytes.NewReader(owned)
	if err := inspectPackage(ctx, reader, target, "github.com/openclaw/crabbox/cmd/crabbox-runner"); err != nil {
		return nil, fmt.Errorf("inspect filesystem artifact: %w", err)
	}
	digest := sha256.Sum256(owned)
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return &Artifact{stream: memoryArtifact{reader}, identity: Identity{
		Target: target, ProtocolVersion: protocol, Size: int64(len(owned)),
		SHA256: hex.EncodeToString(digest[:]), Capability: Filesystem, BuildID: buildID,
	}}, nil
}

type memoryArtifact struct{ *bytes.Reader }

func (memoryArtifact) Close() error { return nil }
