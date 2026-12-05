package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Local seeding freezes metadata and the ordinary complete manifest together;
// origin coherence and its optional file-only fallback are separate contracts.
type preparedLocalGitSeed struct {
	Selection localGitSeedSelection
	Artifact  localGitSeedArtifact
	Snapshot  gitOverlaySnapshot
	Plan      gitLocalSeedPlan
}

func (seed *preparedLocalGitSeed) cleanup() error {
	return errors.Join(seed.Artifact.cleanup(), seed.Snapshot.cleanup())
}

func selectLocalGitSeed(ctx context.Context, repo Repo, configuredBase string) (localGitSeedSelection, error) {
	selection := localGitSeedSelection{}
	head, err := localGitSeedSourceOutput(ctx, repo.Root, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil || !validGitObjectID(head) || (repo.Head != "" && repo.Head != head) {
		return selection, Exit(6, "local Git seed requires the unchanged committed HEAD")
	}
	tree, err := localGitSeedSourceOutput(ctx, repo.Root, "rev-parse", "--verify", "--end-of-options", head+"^{tree}")
	if err != nil || !validGitObjectID(tree) {
		return selection, Exit(6, "local Git seed cannot resolve the selected commit tree offline")
	}
	selection.Head, selection.Tree = head, tree
	base := strings.TrimSpace(configuredBase)
	explicit := base != ""
	if !explicit {
		base = strings.TrimSpace(repo.BaseRef)
	}
	if base == "" {
		return selection, nil
	}
	candidates := []string{base}
	if !strings.HasPrefix(base, "refs/") && !strings.HasPrefix(base, "origin/") && !validGitObjectID(base) {
		candidates = append([]string{"refs/remotes/origin/" + base}, candidates...)
	}
	for _, candidate := range candidates {
		oid, resolveErr := localGitSeedSourceOutput(ctx, repo.Root, "rev-parse", "--verify", "--end-of-options", candidate+"^{commit}")
		if resolveErr != nil || !validGitObjectID(oid) {
			continue
		}
		ref, refErr := localGitSeedSourceOutput(ctx, repo.Root, "rev-parse", "--symbolic-full-name", "--verify", "--end-of-options", candidate)
		if refErr != nil || !strings.HasPrefix(ref, "refs/") {
			ref = "refs/crabbox/local-base"
		}
		selection.Base, selection.BaseRef = oid, ref
		return selection, nil
	}
	if explicit {
		return selection, Exit(6, "local Git seed cannot resolve sync.baseRef locally; choose an available commit or ref")
	}
	return selection, nil
}

func prepareLocalGitSeed(ctx context.Context, repo Repo, cfg Config, force bool, stderr io.Writer) (seed preparedLocalGitSeed, result error) {
	ctx, cancel := context.WithTimeout(ctx, localGitSeedTimeout)
	defer cancel()
	defer func() {
		if result != nil {
			result = errors.Join(result, seed.cleanup())
		}
	}()
	selection, err := selectLocalGitSeed(ctx, repo, cfg.Sync.BaseRef)
	if err != nil {
		return seed, err
	}
	repo.Head = selection.Head
	excludes, err := syncExcludes(repo.Root, cfg)
	if err != nil {
		return seed, err
	}
	seed.Snapshot, err = prepareLocalGitSeedSnapshot(ctx, repo, cfg, excludes)
	if err != nil {
		return seed, Exit(6, "prepare complete local Git seed snapshot: %v", err)
	}
	if err := checkLocalGitSeedPreflight(seed.Snapshot.Manifest, 0, cfg, force, stderr); err != nil {
		return seed, err
	}
	seed.Artifact, err = prepareLocalGitSeedArtifact(ctx, repo.Root, selection, 0)
	if err != nil {
		return seed, Exit(6, "prepare offline local Git metadata: %v", err)
	}
	if err := checkLocalGitSeedPreflight(seed.Snapshot.Manifest, seed.Artifact.ObjectBytes, cfg, force, stderr); err != nil {
		return seed, err
	}
	seed.Selection = selection
	seed.Plan = gitLocalSeedPlan{
		Head: selection.Head, Tree: selection.Tree,
		ObjectFormat: seed.Artifact.ObjectFormat, Digest: seed.Artifact.Digest,
		Refs: seed.Artifact.Refs, PackedBytes: seed.Artifact.PackedBytes,
		RepositoryIdentity: localGitSeedRepositoryIdentity(repo),
	}
	if cfg.Sync.Fingerprint {
		seed.Plan.Fingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte("local-git-seed-v1\n"+seed.Snapshot.Fingerprint+"\n"+seed.Artifact.Digest)))
	}
	return seed, nil
}

// Match the canonical source boundary used by lease claims, and distinguish
// controllers, users and replaced origins without sending source paths or URLs.
func localGitSeedRepositoryIdentity(repo Repo) string {
	host, err := os.Hostname()
	if err != nil || host == "" || repo.Root == "" {
		return "" // Missing identity disables only the optional cache.
	}
	root, err := filepath.Abs(repo.Root)
	if err != nil {
		return ""
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return ""
	}
	identity := strings.Join([]string{"local-git-repository-v1", host, strconv.Itoa(os.Getuid()), root, repo.RemoteURL}, "\x00")
	return fmt.Sprintf("%x", sha256.Sum256([]byte(identity)))
}

func checkLocalGitSeedPreflight(manifest SyncManifest, objectBytes int64, cfg Config, force bool, stderr io.Writer) error {
	if objectBytes < 0 || manifest.Bytes < 0 || objectBytes > math.MaxInt64-manifest.Bytes {
		return Exit(6, "local Git seed size exceeds accounting limits")
	}
	guardrail := FullSyncGuardrailManifest(manifest)
	guardrail.Bytes += objectBytes
	return checkSyncPreflight(guardrail, cfg, force, stderr)
}

func transferLocalGitSeed(ctx context.Context, target SSHTarget, workdir string, seed preparedLocalGitSeed, timeout time.Duration, stderr io.Writer) error {
	if timeout <= 0 || timeout > localGitSeedTimeout {
		timeout = localGitSeedTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	bundle, err := os.Open(seed.Artifact.Path)
	if err != nil {
		return Exit(6, "open prepared local Git seed: %v", err)
	}
	defer bundle.Close()
	command := remoteGitLocalSeed(workdir, seed.Plan)
	if isWindowsNativeTarget(target) {
		command = windowsGitLocalSeed(workdir, seed.Plan)
	}
	if err := runSSHInput(ctx, target, command, bundle, io.Discard, stderr); err != nil {
		return Exit(6, "import local Git seed without origin fallback: %v", err)
	}
	return nil
}

// reuseLocalGitSeed asks the receiver to adopt verified metadata for the exact
// artifact digest from the host cache. It fails open: any
// probe error or miss returns false and the caller streams the bundle.
func reuseLocalGitSeed(ctx context.Context, target SSHTarget, workdir string, seed preparedLocalGitSeed, stderr io.Writer) bool {
	if isWindowsNativeTarget(target) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, localGitSeedTimeout)
	defer cancel()
	out, err := runSSHOutput(ctx, target, remoteGitLocalSeedProbe(workdir, seed.Plan))
	source, ok := localGitSeedProbeSource(out, err)
	if !ok {
		return false
	}
	fmt.Fprintf(stderr, "reusing verified local Git metadata (%s, %d bundle bytes not sent)\n", source, seed.Plan.PackedBytes)
	return true
}

// localGitSeedProbeSource accepts only an explicit receiver acknowledgement on a
// clean exit; every other outcome is a miss and keeps the full transfer.
func localGitSeedProbeSource(out string, err error) (string, bool) {
	source, ok := strings.CutPrefix(out, "reused-")
	if err != nil || !ok || source != "cache" {
		return "", false
	}
	return source, true
}
