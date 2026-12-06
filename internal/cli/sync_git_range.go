package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type gitSeedRangePlan struct {
	base, head, tree, origin, format string
	manifest                         SyncManifest
	pack                             localGitSeedArtifact
}

func prepareGitSeedRange(ctx context.Context, repo Repo, cfg Config, spec string, force bool, stderr io.Writer) (p gitSeedRangePlan, err error) {
	ctx, cancel := context.WithTimeout(ctx, localGitSeedTimeout)
	defer cancel()
	base, head, ok := strings.Cut(spec, "..")
	if !ok || !validGitObjectID(base) || !validGitObjectID(head) || len(base) != len(head) || base == head || head != repo.Head {
		return p, Exit(2, "--git-seed-range requires distinct full BASE..HEAD commit IDs ending at this checkout's HEAD")
	}
	p.base, p.head, p.origin = base, head, normalizeGitRemoteURL(repo.RemoteURL)
	u, e := url.Parse(p.origin)
	if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return p, Exit(2, "--git-seed-range requires a credential-free public HTTPS origin")
	}
	p.format = "sha1"
	if len(head) == 64 {
		p.format = "sha256"
	}
	excludes, err := syncExcludes(repo.Root, cfg)
	if err != nil {
		return p, err
	}
	if excludes.managedSubtree != "" {
		return p, Exit(2, "range transfer cannot include nested managed state")
	}
	objects, err := localGitSeedSourceOutput(ctx, repo.Root, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil || !filepath.IsAbs(objects) {
		return p, Exit(6, "cannot resolve local Git object store")
	}
	owner, err := newSourceSnapshot()
	if err != nil {
		return p, err
	}
	p.pack = localGitSeedArtifact{Root: owner.Root, owner: &owner, Path: filepath.Join(owner.Root, "range.pack")}
	defer func() {
		if err != nil {
			err = errors.Join(err, p.pack.cleanup())
		}
	}()
	readerRoot := filepath.Join(owner.Root, "reader")
	if err = localGitSeedInit(readerRoot, p.format); err != nil {
		return p, err
	}
	// Refs, replace objects, grafts and repository-controlled pack settings never enter this reader.
	if err = os.WriteFile(filepath.Join(readerRoot, "objects", "info", "alternates"), []byte(strconv.Quote(filepath.ToSlash(objects))+"\n"), 0600); err != nil {
		return p, err
	}
	git := func(args ...string) (string, error) { return localGitSeedOutput(ctx, readerRoot, false, args...) }
	if b, e := git("rev-parse", "--verify", base+"^{commit}"); e != nil || b != base {
		return p, Exit(6, "range base is not a local commit")
	}
	if h, e := git("rev-parse", "--verify", head+"^{commit}"); e != nil || h != head {
		return p, Exit(6, "range tip is not a local commit")
	}
	// Match the receiver's depth-one fetch: only the base commit and its tree are available there.
	if err = os.WriteFile(filepath.Join(readerRoot, "shallow"), []byte(base+"\n"), 0600); err != nil {
		return p, err
	}
	if _, e := git("merge-base", "--is-ancestor", base, head); e != nil {
		return p, Exit(6, "range base is not an ancestor of the selected HEAD")
	}
	if merge, e := git("rev-list", "--merges", "--max-count=1", spec, "--"); e != nil || merge != "" {
		return p, Exit(6, "select a linear unpublished range; merged side histories are not imported")
	}
	p.tree, err = git("rev-parse", "--verify", head+"^{tree}")
	if err != nil {
		return p, err
	}
	var listing bytes.Buffer
	if err = runLocalGitSeedCommand(ctx, localGitSeedCommand(ctx, readerRoot, false, "ls-tree", "-r", "-l", "-z", "--full-tree", head), &boundedGitSeedWriter{dst: &listing, remaining: localGitSeedMaxMetadata}); err != nil {
		return p, err
	}
	includes := syncIncludes(cfg)
	for _, record := range splitNul(listing.Bytes()) {
		metadata, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(metadata)
		if !ok || len(fields) != 4 || fields[1] != "blob" || !safeRepoRel(name) {
			return p, Exit(6, "range checkout requires ordinary Git files without submodules")
		}
		if pathExcludedByRules(name, excludes, gitModeIsRegular(fields[0])) || !pathIncluded(name, includes) {
			continue
		}
		n, e := strconv.ParseInt(fields[3], 10, 64)
		if e != nil || n < 0 || n > localGitSeedMaxBytes || p.manifest.Bytes > math.MaxInt64-n {
			return p, Exit(6, "range checkout blob size is unsupported")
		}
		p.manifest.Files = append(p.manifest.Files, name)
		p.manifest.Bytes += n
	}
	reader, err := newLocalGitSeedReader(ctx, readerRoot, p.format)
	if err != nil {
		return p, err
	}
	defer reader.close()
	var ids strings.Builder
	err = localGitSeedEnumerationOutput(ctx, localGitSeedCommand(ctx, readerRoot, false, "rev-list", "--objects", "--no-object-names", spec, "--"), p.format, func(oid string) error {
		obj, e := reader.request("info", oid)
		if e != nil {
			return e
		}
		if e = obj.account(&p.pack.ObjectBytes, 8*localGitSeedMaxBytes); e != nil {
			return e
		}
		ids.WriteString(oid)
		ids.WriteByte('\n')
		p.pack.ObjectCount++
		return nil
	})
	if err != nil {
		return p, err
	}
	if err = checkLocalGitSeedPreflight(p.manifest, p.pack.ObjectBytes, cfg, force, stderr); err != nil {
		return p, err
	}
	f, err := os.OpenFile(p.pack.Path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return p, err
	}
	pack := localGitSeedCommand(ctx, readerRoot, false, "pack-objects", "--stdout", "--no-reuse-delta", "--no-reuse-object", "--window-memory=32m", "--threads=1")
	pack.Stdin = strings.NewReader(ids.String())
	w := &boundedGitSeedWriter{dst: f, remaining: localGitSeedMaxBytes}
	err = errors.Join(runLocalGitSeedCommand(ctx, pack, w), f.Close())
	p.pack.PackedBytes = w.written
	return p, err
}

func verifyRangeCheckout(workdir, head, tree string) string {
	script := "set -eu\ncd " + shellPathQuote(workdir) + "\n" + remoteGitOriginTransportFunctions() + "\ntest -d .git && test ! -L .git && test \"$(origin_git rev-parse --show-toplevel)\" = \"$(pwd -P)\" && test \"$(origin_git rev-parse --verify HEAD^{commit})\" = " + shellQuote(head)
	if tree != "" {
		script += " && test \"$(origin_git rev-parse --verify HEAD^{tree})\" = " + shellQuote(tree)
	}
	return remoteHermeticPOSIXControlCommand(script)
}

func importGitSeedRange(ctx context.Context, target SSHTarget, workdir string, p gitSeedRangePlan) error {
	ctx, cancel := context.WithTimeout(ctx, localGitSeedTimeout)
	defer cancel()
	prefix := "set -eu\numask 077\n" + remoteGitOriginTransportFunctions() + "\nwd=" + shellAbsolutePath(workdir) + "\n"
	// Fetch and verify anonymously in an empty lease workspace before any private bytes leave the controller.
	prepare := prefix + `mkdir -p -- "$wd"
cd -L -- "$wd"
test "$(pwd -P)" = "$(pwd -L)" && test "$(ls -A && printf .)" = . || exit 1
origin_git init -q --template= --object-format=` + shellQuote(p.format) + ` .
origin_git -c http.followRedirects=false fetch -q --no-tags --depth=1 ` + shellQuote(p.origin) + " " + shellQuote(p.base) + ` </dev/null
test "$(origin_git rev-parse --verify FETCH_HEAD^{commit})" = ` + shellQuote(p.base)
	if err := runSSHQuiet(ctx, target, remoteHermeticPOSIXControlCommand(prepare)); err != nil {
		return Exit(6, "could not verify the exact public base in a fresh workspace; unpublished range not sent: %v", err)
	}
	file, err := os.Open(p.pack.Path)
	if err != nil {
		return err
	}
	defer file.Close()
	importPack := prefix + `cd -P -- "$wd"
origin_git index-pack --strict --stdin >/dev/null
origin_git merge-base --is-ancestor ` + shellQuote(p.base) + " " + shellQuote(p.head) + `
test "$(origin_git rev-parse --verify ` + shellQuote(p.head+"^{tree}") + `)" = ` + shellQuote(p.tree) + `
origin_git update-ref --no-deref HEAD ` + shellQuote(p.head) + `
origin_git read-tree HEAD`
	if err := runSSHInputStream(ctx, target, remoteHermeticPOSIXControlCommand(importPack), file, io.Discard, io.Discard); err != nil {
		return Exit(6, "could not import and verify the selected Git range; command not started: %v", err)
	}
	if err := runSSHInput(ctx, target, remoteHermeticPOSIXControlCommand(prefix+"cd -P -- \"$wd\"\norigin_git checkout-index --stdin -z"), bytes.NewReader(p.manifest.NUL()), io.Discard, io.Discard); err != nil {
		return Exit(6, "could not materialize selected Git files; command not started: %v", err)
	}
	if err := runSSHQuiet(ctx, target, verifyRangeCheckout(workdir, p.head, p.tree)); err != nil {
		return fmt.Errorf("exact Git HEAD/tree verification failed; command not started: %w", err)
	}
	return nil
}
