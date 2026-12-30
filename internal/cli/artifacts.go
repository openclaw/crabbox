package cli

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type artifactFile struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	Path string `json:"path"`
	URL  string `json:"url,omitempty"`
	Key  string `json:"key,omitempty"`

	rootName       string
	sourceInfo     os.FileInfo
	bundleDirInfos []os.FileInfo
	bundleOutputs  []artifactBundleOutput
	snapshotFile   *os.File
	snapshotOffset int64
	snapshotSize   int64
	snapshotHash   string
	snapshotValid  bool
}

type artifactBundleOutput struct {
	rootName string
	info     os.FileInfo
}

type artifactBundleMetadata struct {
	CreatedAt string `json:"createdAt"`
	Version   string `json:"crabboxVersion"`
	LeaseID   string `json:"leaseId,omitempty"`
	Slug      string `json:"slug,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Network   string `json:"network,omitempty"`
	TargetOS  string `json:"targetOS,omitempty"`
	RunID     string `json:"runId,omitempty"`
}

type artifactCollectResult struct {
	Directory string                 `json:"directory"`
	Files     []artifactFile         `json:"files"`
	Metadata  artifactBundleMetadata `json:"metadata"`
	Warnings  []artifactWarning      `json:"warnings,omitempty"`
	Error     *artifactCollectError  `json:"error,omitempty"`
}

type artifactCollectError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type artifactWarning struct {
	Problem  string   `json:"problem"`
	Detail   string   `json:"detail,omitempty"`
	Rescue   []string `json:"rescue,omitempty"`
	Fallback string   `json:"fallback,omitempty"`
}

type artifactPublishOptions struct {
	Directory        string
	Storage          string
	Bucket           string
	Prefix           string
	BaseURL          string
	PR               int
	Repo             string
	Template         string
	Summary          string
	SummaryFile      string
	Region           string
	Profile          string
	EndpointURL      string
	ACL              string
	Presign          bool
	Expires          time.Duration
	DryRun           bool
	NoComment        bool
	NoManifest       bool
	ChildEnvDenylist []string
}

func (a App) artifactsCollect(ctx context.Context, args []string) error {
	defaults := defaultConfig()
	fs := newFlagSet("artifacts collect", a.Stderr)
	provider := registerProviderSelectionFlag(fs, defaults, "provider: hetzner, aws, or ssh")
	id := fs.String("id", "", "lease id or slug")
	output := fs.String("output", "", "artifact bundle directory")
	runID := fs.String("run", "", "optional run ID for authenticated evidence references")
	all := fs.Bool("all", false, "collect screenshot, video, GIF, doctor/status, logs, and metadata")
	screenshot := fs.Bool("screenshot", true, "capture desktop screenshot")
	video := fs.Bool("video", false, "record desktop video")
	gif := fs.Bool("gif", false, "create trimmed GIF from recorded video")
	contactSheet := fs.Bool("contact-sheet", true, "create a sampled contact sheet PNG next to recorded video")
	noContactSheet := fs.Bool("no-contact-sheet", false, "skip contact sheet generation")
	doctor := fs.Bool("doctor", true, "write desktop doctor output")
	webvncStatus := fs.Bool("webvnc-status", true, "write WebVNC portal status when coordinator is configured")
	metadata := fs.Bool("metadata", true, "write metadata.json")
	duration := fs.Duration("duration", 10*time.Second, "video capture duration")
	fps := fs.Float64("fps", 15, "video frames per second")
	gifWidth := fs.Int("gif-width", defaultMediaPreviewWidth, "trimmed GIF width")
	gifFPS := fs.Float64("gif-fps", defaultMediaPreviewFPS, "trimmed GIF frames per second")
	contactSheetFrames := fs.Int("contact-sheet-frames", 5, "number of sampled frames in the contact sheet")
	contactSheetCols := fs.Int("contact-sheet-cols", 5, "contact sheet columns")
	contactSheetWidth := fs.Int("contact-sheet-width", 320, "width of each contact sheet tile")
	reclaim := fs.Bool("reclaim", false, "claim this lease for the current repo")
	providerFlags := registerProviderFlags(fs, defaults)
	targetFlags := registerTargetFlags(fs, defaults)
	networkFlags := registerNetworkModeFlag(fs, defaults)
	jsonOut := fs.Bool("json", false, "print machine-readable result")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	setIDFromFirstArg(fs, id)
	if *all {
		*video = true
		*gif = true
	}
	if *gif && !*video {
		return Exit(2, "artifacts collect --gif requires --video or --all")
	}
	if *duration <= 0 {
		return Exit(2, "artifacts collect --duration must be positive")
	}
	if *fps <= 0 {
		return Exit(2, "artifacts collect --fps must be positive")
	}
	if *gifWidth <= 0 {
		return Exit(2, "artifacts collect --gif-width must be positive")
	}
	if *gifFPS <= 0 {
		return Exit(2, "artifacts collect --gif-fps must be positive")
	}
	if *contactSheetFrames <= 0 {
		return Exit(2, "artifacts collect --contact-sheet-frames must be positive")
	}
	if *contactSheetCols <= 0 {
		return Exit(2, "artifacts collect --contact-sheet-cols must be positive")
	}
	if *contactSheetWidth <= 0 {
		return Exit(2, "artifacts collect --contact-sheet-width must be positive")
	}
	if *noContactSheet {
		*contactSheet = false
	}
	needsDesktop := artifactCollectNeedsDesktop(*screenshot, *video, *doctor, *webvncStatus)
	cfg, err := loadLeaseTargetConfig(fs, *provider, targetFlags, networkFlags, leaseTargetConfigOptions{LeaseID: *id, Desktop: needsDesktop})
	if err != nil {
		return err
	}
	if err := applyProviderFlags(&cfg, fs, providerFlags); err != nil {
		return err
	}
	if isBlacksmithProvider(cfg.Provider) {
		return Exit(2, "artifacts collect is not supported for provider=%s; Blacksmith owns machine connectivity", cfg.Provider)
	}
	if err := requireLeaseID(*id, "crabbox artifacts collect --id <lease-id-or-slug> [--output <dir>]", cfg); err != nil {
		return err
	}
	server, target, leaseID, err := a.resolveNetworkLeaseTargetForRepoWithConfig(ctx, &cfg, *id, true, *reclaim)
	if err != nil {
		return err
	}
	if isStaticProvider(cfg.Provider) && target.TargetOS != targetLinux {
		return Exit(2, "desktop artifacts are not collected from static %s hosts because those are existing host machines, not Crabbox-created desktops", target.TargetOS)
	}
	if err := enforceManagedLeaseCapabilities(cfg, server, leaseID); err != nil {
		return err
	}
	if err := a.claimAndTouchLeaseTarget(ctx, cfg, &server, target, leaseID, *reclaim); err != nil {
		return err
	}
	dir := strings.TrimSpace(*output)
	explicitOutput := dir != ""
	if dir == "" {
		dir = defaultArtifactBundleDir(leaseID, ServerSlug(server))
	}
	if err := ensureArtifactBundleDir(dir, explicitOutput); err != nil {
		return Exit(2, "create artifact directory: %v", err)
	}

	result := artifactCollectResult{
		Directory: dir,
		Metadata: artifactBundleMetadata{
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
			Version:   currentVersion(),
			LeaseID:   leaseID,
			Slug:      ServerSlug(server),
			Provider:  cfg.Provider,
			Network:   string(cfg.Network),
			TargetOS:  target.TargetOS,
			RunID:     strings.TrimSpace(*runID),
		},
	}
	addFile := func(kind, path string) {
		result.Files = append(result.Files, artifactFile{Kind: kind, Name: filepath.Base(path), Path: path})
	}
	fail := func(err error, warning artifactWarning) error {
		return a.finishArtifactCollectFailure(&result, *jsonOut, err, warning)
	}

	if strings.TrimSpace(*runID) != "" {
		// The binding is the durable metadata for this collection. Fetching
		// lease diagnostic files would create separate unaudited copies.
		result.Metadata.Slug = ""
		runLogChildEnvDenylist := appendUniqueStrings(
			externalDesktopChildEnvDenylist(defaults, defaults.TargetOS),
			target.ChildEnvDenylist...,
		)
		bindingPath, err := collectArtifactRunReference(ctx, cfg, runLogChildEnvDenylist, strings.TrimSpace(*runID), leaseID, dir)
		if err != nil {
			return fail(err, artifactWarning{Problem: rescueArtifactCaptureFailed, Detail: err.Error(), Rescue: []string{"crabbox logs " + strings.TrimSpace(*runID)}})
		}
		addFile("run-reference", bindingPath)
	}
	if *metadata && result.Metadata.RunID == "" {
		path := filepath.Join(dir, "metadata.json")
		if err := writeJSONFile(path, result.Metadata); err != nil {
			return err
		}
		addFile("metadata", path)
	}
	if *screenshot {
		if err := waitForLoopbackVNC(ctx, &target); err != nil {
			return fail(err, artifactWarning{
				Problem: rescueVNCTargetUnreachable,
				Detail:  err.Error(),
				Rescue:  []string{desktopDoctorCommand(rescueContext{Cfg: cfg, Target: target, LeaseID: leaseID})},
			})
		}
		path := filepath.Join(dir, "screenshot.png")
		if err := captureDesktopScreenshot(ctx, cfg, target, path); err != nil {
			return fail(err, artifactWarning{
				Problem: classifyDesktopFailure(err.Error()),
				Detail:  err.Error(),
				Rescue:  []string{desktopDoctorCommand(rescueContext{Cfg: cfg, Target: target, LeaseID: leaseID})},
			})
		}
		addFile("screenshot", path)
	}
	if *doctor && result.Metadata.RunID == "" {
		path := filepath.Join(dir, "doctor.txt")
		out, err := runSSHOutput(ctx, target, desktopDoctorRemoteCommand(target))
		if err != nil {
			doctorErr := Exit(5, "desktop doctor failed: %v", err)
			return fail(doctorErr, artifactWarning{
				Problem: classifyDesktopFailure(out),
				Detail:  trimFailureDetail(out),
				Rescue:  []string{desktopDoctorCommand(rescueContext{Cfg: cfg, Target: target, LeaseID: leaseID})},
			})
		}
		if err := os.WriteFile(path, []byte(out+"\n"), 0o644); err != nil {
			return Exit(2, "write doctor artifact: %v", err)
		}
		addFile("doctor", path)
	}
	if *webvncStatus && result.Metadata.RunID == "" {
		if path, ok, err := a.writeArtifactWebVNCStatus(ctx, cfg, target, leaseID, dir, &result.Warnings); err != nil {
			return err
		} else if ok {
			addFile("webvnc-status", path)
		}
	}

	if *video {
		if target.TargetOS != targetLinux && !isWindowsNativeTarget(target) {
			err := Exit(2, "artifacts collect --video currently requires target=linux with ffmpeg/x11grab or native Windows desktop capture")
			return fail(err, artifactWarning{
				Problem: rescueArtifactCaptureFailed,
				Detail:  err.Error(),
				Rescue:  []string{desktopDoctorCommand(rescueContext{Cfg: cfg, Target: target, LeaseID: leaseID})},
			})
		}
		path := filepath.Join(dir, "screen.mp4")
		if err := captureDesktopVideo(ctx, target, path, *duration, *fps); err != nil {
			return fail(err, artifactWarning{
				Problem: classifyDesktopFailure(err.Error()),
				Detail:  err.Error(),
				Rescue:  []string{desktopDoctorCommand(rescueContext{Cfg: cfg, Target: target, LeaseID: leaseID})},
			})
		}
		addFile("video", path)
		if *contactSheet {
			contactPath := filepath.Join(dir, "screen.contact.png")
			if err := createMediaContactSheet(ctx, mediaContactSheetOptions{
				Input:            path,
				Output:           contactPath,
				ChildEnvDenylist: target.ChildEnvDenylist,
				Frames:           *contactSheetFrames,
				Cols:             *contactSheetCols,
				Width:            *contactSheetWidth,
			}); err != nil {
				appendContactSheetWarning(&result.Warnings, err)
			} else {
				addFile("contact-sheet", contactPath)
			}
		}
		if *gif {
			gifPath := filepath.Join(dir, "screen.trimmed.gif")
			trimmedPath := filepath.Join(dir, "screen.trimmed.mp4")
			options := defaultMediaPreviewOptions(path, gifPath, trimmedPath)
			options.ChildEnvDenylist = target.ChildEnvDenylist
			options.Width = *gifWidth
			options.FPS = *gifFPS
			preview, err := createMediaPreview(ctx, options)
			if err != nil {
				return fail(err, artifactWarning{
					Problem: rescueArtifactCaptureFailed,
					Detail:  err.Error(),
				})
			}
			addFile("gif", preview.Output)
			if preview.TrimmedVideoOutput != "" {
				addFile("trimmed-video", preview.TrimmedVideoOutput)
			}
		}
	}
	sortArtifactFiles(result.Files)
	if result.Files == nil {
		result.Files = []artifactFile{}
	}
	if *jsonOut {
		enc := json.NewEncoder(a.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}
	for _, warning := range result.Warnings {
		printArtifactWarning(a.Stdout, warning)
	}
	fmt.Fprintf(a.Stdout, "artifacts: %s\n", dir)
	for _, file := range result.Files {
		fmt.Fprintf(a.Stdout, "%s: %s\n", file.Kind, file.Path)
	}
	fmt.Fprintf(a.Stdout, "publish: crabbox artifacts publish --dir %s --pr <n>\n", strings.Join(readableShellWords([]string{dir}), " "))
	return nil
}

func artifactCollectNeedsDesktop(screenshot, video, doctor, webvncStatus bool) bool {
	return screenshot || video || doctor || webvncStatus
}

func (a App) finishArtifactCollectFailure(result *artifactCollectResult, jsonOut bool, err error, warning artifactWarning) error {
	if result == nil {
		return err
	}
	sortArtifactFiles(result.Files)
	if result.Files == nil {
		result.Files = []artifactFile{}
	}
	if strings.TrimSpace(warning.Problem) != "" {
		result.Warnings = append(result.Warnings, normalizeArtifactWarning(warning))
	}
	result.Error = &artifactCollectError{
		Code:    artifactErrorCode(result.Warnings),
		Message: strings.TrimSpace(err.Error()),
	}
	if jsonOut {
		enc := json.NewEncoder(a.Stdout)
		enc.SetIndent("", "  ")
		if encodeErr := enc.Encode(result); encodeErr != nil {
			return encodeErr
		}
		return err
	}
	for _, warning := range result.Warnings {
		printArtifactWarning(a.Stdout, warning)
	}
	return err
}

func (a App) artifactsVideo(ctx context.Context, args []string) error {
	target, cfg, leaseID, err := a.desktopCommandTarget(ctx, "artifacts video", args, false)
	if err != nil {
		return err
	}
	output, _ := stringFlagValue(args, "output")
	if strings.TrimSpace(output) == "" {
		output = "crabbox-" + NormalizeLeaseSlug(leaseID) + "-screen.mp4"
	}
	duration := durationFlagValue(args, "duration", 10*time.Second)
	fps := floatFlagValue(args, "fps", 15)
	if duration <= 0 {
		return Exit(2, "artifacts video --duration must be positive")
	}
	if fps <= 0 {
		return Exit(2, "artifacts video --fps must be positive")
	}
	contactEnabled := boolFlagValueOr(args, "contact-sheet", true) && !boolFlagPresent(args, "no-contact-sheet")
	contactPath, _ := stringFlagValue(args, "contact-sheet-output")
	if strings.TrimSpace(contactPath) == "" {
		contactPath = contactSheetPathForVideo(output)
	}
	contactFrames := intFlagValueOr(args, "contact-sheet-frames", 5)
	contactCols := intFlagValueOr(args, "contact-sheet-cols", 5)
	contactWidth := intFlagValueOr(args, "contact-sheet-width", 320)
	if contactFrames <= 0 {
		return Exit(2, "artifacts video --contact-sheet-frames must be positive")
	}
	if contactCols <= 0 {
		return Exit(2, "artifacts video --contact-sheet-cols must be positive")
	}
	if contactWidth <= 0 {
		return Exit(2, "artifacts video --contact-sheet-width must be positive")
	}
	if err := rejectWaylandDesktopVideoTarget(ctx, target, "artifacts video"); err != nil {
		return err
	}
	if err := captureDesktopVideo(ctx, target, output, duration, fps); err != nil {
		printRescue(a.Stdout, classifyDesktopFailure(err.Error()), err.Error(), desktopDoctorCommand(rescueContext{Cfg: cfg, Target: target, LeaseID: leaseID}))
		return err
	}
	fmt.Fprintf(a.Stdout, "video: %s\n", output)
	if contactEnabled {
		if err := createMediaContactSheet(ctx, mediaContactSheetOptions{
			Input:            output,
			Output:           contactPath,
			ChildEnvDenylist: target.ChildEnvDenylist,
			Frames:           contactFrames,
			Cols:             contactCols,
			Width:            contactWidth,
		}); err != nil {
			printContactSheetWarning(a.Stdout, err)
		} else {
			fmt.Fprintf(a.Stdout, "contact-sheet: %s\n", contactPath)
		}
	}
	return nil
}

func (a App) artifactsTemplate(args []string) error {
	initialKind := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		initialKind = args[0]
		args = args[1:]
	}
	fs := newFlagSet("artifacts template", a.Stderr)
	kind := fs.String("kind", initialKind, "template kind: openclaw or mantis")
	before := fs.String("before", "", "before screenshot/GIF URL or path")
	after := fs.String("after", "", "after screenshot/GIF URL or path")
	summary := fs.String("summary", "", "summary text")
	summaryFile := fs.String("summary-file", "", "summary markdown file")
	output := fs.String("output", "", "output markdown path; stdout when omitted")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	text, err := summaryText(*summary, *summaryFile)
	if err != nil {
		return err
	}
	body := artifactTemplateMarkdown(*kind, text, *before, *after, nil)
	if strings.TrimSpace(*output) == "" {
		fmt.Fprint(a.Stdout, body)
		return nil
	}
	if err := os.WriteFile(*output, []byte(body), 0o644); err != nil {
		return Exit(2, "write template: %v", err)
	}
	fmt.Fprintf(a.Stdout, "template: %s\n", *output)
	return nil
}

func (a App) artifactsPublish(ctx context.Context, args []string) error {
	opts, err := parseArtifactPublishOptions(args, a.Stderr)
	if err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if err := ValidateProviderCredentialDestination(cfg); err != nil {
		return err
	}
	opts.ChildEnvDenylist = appendUniqueStrings(opts.ChildEnvDenylist, externalDesktopChildEnvDenylist(cfg, cfg.TargetOS)...)
	published, bodyPath, manifestPath, err := a.publishArtifactDirectory(ctx, opts)
	if err != nil {
		return err
	}
	for _, file := range published {
		if file.URL != "" {
			fmt.Fprintf(a.Stdout, "%s: %s\n", file.Kind, file.URL)
		} else {
			fmt.Fprintf(a.Stdout, "%s: %s\n", file.Kind, file.Path)
		}
	}
	fmt.Fprintf(a.Stdout, "markdown: %s\n", bodyPath)
	if manifestPath != "" {
		fmt.Fprintf(a.Stdout, "manifest: %s\n", manifestPath)
	}
	return nil
}

func (a App) artifactsList(ctx context.Context, args []string) error {
	fs := newFlagSet("artifacts list", a.Stderr)
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	ref := ""
	if fs.NArg() > 0 {
		ref = fs.Arg(0)
	}
	manifest, path, err := readArtifactManifestRef(ctx, ref)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(manifest)
	}
	if path != "" {
		fmt.Fprintf(a.Stdout, "manifest: %s\n", path)
	}
	for _, file := range manifest.Files {
		location := firstNonBlank(file.URL, file.Path, file.Name)
		var size int64
		if file.Size != nil {
			size = *file.Size
		}
		fmt.Fprintf(a.Stdout, "%s name=%s size=%d sha256=%s content_type=%s access=%s url=%s\n",
			file.Kind, file.Name, size, blank(file.SHA256, "-"), blank(file.ContentType, "-"), blank(file.AccessPolicy, "-"), location)
	}
	return nil
}

func (a App) artifactsPull(ctx context.Context, args []string) error {
	fs := newFlagSet("artifacts pull", a.Stderr)
	output := fs.String("output", "", "output directory")
	overwrite := fs.Bool("overwrite", false, "replace existing files")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	ref := ""
	if fs.NArg() > 0 {
		ref = fs.Arg(0)
	}
	if *output == "" {
		return Exit(2, "artifacts pull requires --output")
	}
	result, err := pullArtifactManifest(ctx, ref, *output, *overwrite)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(result)
	}
	for _, file := range result.Files {
		fmt.Fprintf(a.Stdout, "pulled: %s bytes=%d sha256=%s\n", file.Path, file.Size, blank(file.SHA256, "-"))
	}
	return nil
}

func (a App) publishArtifactDirectory(ctx context.Context, opts artifactPublishOptions) ([]artifactFile, string, string, error) {
	var err error
	var coord *CoordinatorClient
	if opts.Storage == "auto" || opts.Storage == "broker" {
		cfg, cfgErr := loadConfig()
		if cfgErr != nil {
			return nil, "", "", cfgErr
		}
		var useCoordinator bool
		coord, useCoordinator, err = newCoordinatorClient(cfg)
		if err != nil {
			return nil, "", "", err
		}
		if coord != nil {
			coord.ChildEnvDenylist = appendUniqueStrings(coord.ChildEnvDenylist, opts.ChildEnvDenylist...)
		}
		if opts.Storage == "auto" {
			if useCoordinator && coord.hasConfiguredAuth() {
				opts.Storage = "broker"
			} else {
				opts.Storage = "local"
			}
		}
	}
	ensureArtifactPublishPrefix(&opts)
	absDirectory, err := filepath.Abs(opts.Directory)
	if err != nil {
		return nil, "", "", Exit(2, "resolve artifact directory: %v", err)
	}
	bundleRoot, err := os.OpenRoot(opts.Directory)
	if err != nil {
		return nil, "", "", Exit(2, "read artifact directory: %v", err)
	}
	defer bundleRoot.Close()
	resolvedDirectory, rootInfo, err := validateArtifactBundleRoot(bundleRoot, absDirectory)
	if err != nil {
		return nil, "", "", err
	}
	var summaryBinding *artifactSummaryBinding
	if strings.TrimSpace(opts.SummaryFile) != "" {
		summaryBinding, err = bindArtifactSummaryFile(opts.SummaryFile)
		if err != nil {
			return nil, "", "", err
		}
		defer summaryBinding.file.Close()
	}
	files, err := listArtifactBundleRoot(bundleRoot, opts.Directory)
	if err != nil {
		return nil, "", "", err
	}
	if binding, bound, err := artifactRunBinding(bundleRoot, files); err != nil {
		return nil, "", "", err
	} else if bound {
		published, markdown, manifest, err := publishRunEvidenceReferences(ctx, bundleRoot, coord, opts, binding)
		if err == nil && len(files) > 1 && a.Stderr != nil {
			fmt.Fprintf(a.Stderr, "%d additional bundle files remain local\n", len(files)-1)
		}
		return published, markdown, manifest, err
	}
	if len(files) == 0 {
		return nil, "", "", Exit(2, "artifact directory has no files: %s", opts.Directory)
	}
	publishFiles := files
	cleanupSnapshots := func() {}
	needsSnapshots := opts.Storage != "local" && !opts.DryRun
	if needsSnapshots || !opts.NoManifest || opts.Storage == "broker" {
		publishFiles, cleanupSnapshots, err = prepareArtifactFiles(bundleRoot, files, needsSnapshots)
		if err != nil {
			return nil, "", "", err
		}
	}
	defer cleanupSnapshots()
	summary, err := artifactPublishSummaryText(
		opts.Summary,
		summaryBinding,
		artifactSummaryInsideBundle(absDirectory, resolvedDirectory, rootInfo, summaryBinding, files),
		bundleRoot,
		publishFiles,
	)
	if err != nil {
		return nil, "", "", err
	}
	var published []artifactFile
	if opts.Storage == "broker" {
		published, err = publishArtifactFilesBroker(ctx, coord, opts, publishFiles)
	} else {
		published, err = publishArtifactFiles(ctx, opts, publishFiles)
	}
	if err != nil {
		return nil, "", "", err
	}
	manifestPath := ""
	if !opts.NoManifest {
		var manifestData []byte
		manifestPath, manifestData, err = writeArtifactManifest(bundleRoot, opts, published)
		if err != nil {
			return nil, "", "", err
		}
		manifestFiles := []artifactFile{{Kind: "manifest", Name: artifactManifestFilename, Path: manifestPath}}
		cleanupManifestSnapshot := func() {}
		if opts.Storage != "local" && !opts.DryRun {
			manifestFiles, cleanupManifestSnapshot, err = snapshotArtifactData(bundleRoot, manifestFiles[0], manifestData)
			if err != nil {
				return nil, "", "", err
			}
		} else {
			manifestFiles[0] = validatedArtifactData(manifestFiles[0], manifestData)
		}
		defer cleanupManifestSnapshot()
		var manifestPublished []artifactFile
		if opts.Storage == "broker" {
			manifestPublished, err = publishArtifactFilesBroker(ctx, coord, opts, manifestFiles)
		} else {
			manifestPublished, err = publishArtifactFiles(ctx, opts, manifestFiles)
		}
		if err != nil {
			return nil, "", "", err
		}
		published = append(published, manifestPublished...)
	}
	body := artifactTemplateMarkdown(opts.Template, summary, "", "", published)
	bodyPath := filepath.Join(opts.Directory, "published-artifacts.md")
	// artifactTemplateMarkdown embeds each file's URL. Restrict the summary only when one of
	// those URLs is a presigned bearer capability; a public or local summary is meant to be
	// shared, so it keeps the readable mode it has always had.
	if artifactFilesContainSignedURL(published) {
		err = writePrivateArtifactBundleFile(bundleRoot, "published-artifacts.md", []byte(body))
	} else {
		err = writeArtifactBundleFile(bundleRoot, "published-artifacts.md", []byte(body), 0o644)
	}
	if err != nil {
		return nil, "", "", err
	}
	if opts.PR > 0 && !opts.NoComment {
		if opts.Storage == "local" && opts.BaseURL == "" {
			return nil, "", "", Exit(2, "artifacts publish --pr needs brokered publishing, --storage s3|r2|cloudflare, or --base-url for already-hosted local assets")
		}
		if opts.DryRun {
			fmt.Fprintf(a.Stdout, "dry-run comment: gh issue comment %d --body-file %s\n", opts.PR, bodyPath)
		} else if err := postGitHubPRComment(ctx, opts, []byte(body)); err != nil {
			return nil, "", "", err
		}
	}
	return published, bodyPath, manifestPath, nil
}

func defaultArtifactBundleDir(leaseID, slug string) string {
	name := strings.TrimSpace(slug)
	if name == "" {
		name = leaseID
	}
	if name == "" {
		name = time.Now().UTC().Format("20060102-150405")
	}
	return filepath.Join("artifacts", NormalizeLeaseSlug(name))
}

func ensureArtifactBundleDir(path string, explicitOutput bool) error {
	if explicitOutput {
		return os.MkdirAll(path, 0o755)
	}
	return ensurePrivateRunOutputDir(path)
}

func writeJSONFile(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return Exit(2, "encode %s: %v", path, err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return Exit(2, "write %s: %v", path, err)
	}
	return nil
}

func writePrivateArtifactJSONFile(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return Exit(2, "encode %s: %v", path, err)
	}
	data = append(data, '\n')
	if err := writePrivateRunOutputFile(path, data); err != nil {
		return Exit(2, "write %s: %v", path, err)
	}
	return nil
}

func (a App) writeArtifactWebVNCStatus(ctx context.Context, cfg Config, target SSHTarget, leaseID, dir string, warnings *[]artifactWarning) (string, bool, error) {
	if isStaticProvider(cfg.Provider) || isBlacksmithProvider(cfg.Provider) {
		return "", false, nil
	}
	coord, useCoordinator, err := newTargetCoordinatorClient(cfg)
	if err != nil || !useCoordinator || !coord.hasConfiguredAuth() {
		return "", false, nil
	}
	status, err := coord.WebVNCStatus(ctx, leaseID)
	path := filepath.Join(dir, "webvnc-status.json")
	payload := map[string]any{"leaseId": leaseID, "target": target.TargetOS}
	if err != nil {
		payload["error"] = err.Error()
		rescueCtx := rescueContext{Cfg: cfg, Target: target, LeaseID: leaseID}
		appendArtifactWarning(warnings, rescueVNCBridgeDisconnected, err.Error(), webVNCStatusRescueCommand(rescueCtx), webVNCResetRescueCommand(rescueCtx))
	} else {
		payload["status"] = status
		rescueCtx := rescueContext{Cfg: cfg, Target: target, LeaseID: leaseID}
		if !status.BridgeConnected {
			appendArtifactWarning(warnings, rescueVNCBridgeNotRunning, "portal has no active WebVNC bridge for this lease", webVNCDaemonStartRescueCommand(rescueCtx), webVNCResetRescueCommand(rescueCtx))
		} else if webVNCObserverSlotsExhausted(status) {
			appendArtifactWarning(warnings, rescueVNCObserverSlotsFull, "all WebVNC observer slots are in use or stale", webVNCDaemonStartRescueCommand(rescueCtx), webVNCResetRescueCommand(rescueCtx))
		}
	}
	if err := writeJSONFile(path, payload); err != nil {
		return "", false, err
	}
	return path, true, nil
}

func appendArtifactWarning(warnings *[]artifactWarning, problem, detail string, rescue ...string) {
	if warnings == nil {
		return
	}
	clean := normalizeArtifactWarning(artifactWarning{Problem: problem, Detail: detail, Rescue: rescue})
	if clean.Problem != "" {
		*warnings = append(*warnings, clean)
	}
}

func appendContactSheetWarning(warnings *[]artifactWarning, err error) {
	appendArtifactWarning(warnings, rescueArtifactCaptureFailed, "contact-sheet skipped: "+err.Error())
}

func normalizeArtifactWarning(warning artifactWarning) artifactWarning {
	clean := artifactWarning{
		Problem:  strings.TrimSpace(warning.Problem),
		Detail:   strings.TrimSpace(warning.Detail),
		Fallback: strings.TrimSpace(warning.Fallback),
	}
	for _, command := range warning.Rescue {
		if strings.TrimSpace(command) != "" {
			clean.Rescue = append(clean.Rescue, strings.TrimSpace(command))
		}
	}
	return clean
}

func artifactErrorCode(warnings []artifactWarning) string {
	if len(warnings) == 0 || strings.TrimSpace(warnings[len(warnings)-1].Problem) == "" {
		return "artifact_collect_failed"
	}
	return NormalizeLeaseSlug(warnings[len(warnings)-1].Problem)
}

func printArtifactWarning(w io.Writer, warning artifactWarning) {
	printRescueWithFallback(w, warning.Problem, warning.Detail, warning.Fallback, warning.Rescue...)
}

func collectArtifactRunReference(ctx context.Context, cfg Config, childEnvDenylist []string, runID, leaseID, dir string) (string, error) {
	coord, configured, err := newCoordinatorClient(cfg)
	if err != nil {
		return "", err
	}
	if !configured {
		return "", Exit(2, "command requires a configured coordinator")
	}
	coord.ChildEnvDenylist = appendUniqueStrings(coord.ChildEnvDenylist, childEnvDenylist...)
	binding := runArtifactBinding{RunID: runID, LeaseID: leaseID, Coordinator: coordinatorHistoryReference(coord.BaseURL)}
	if !validArtifactEvidenceRunID(runID) || !IsCanonicalLeaseID(leaseID) || binding.Coordinator == "" {
		return "", Exit(2, "invalid run evidence binding")
	}
	path := filepath.Join(dir, runArtifactBindingFile)
	// A partial collection must still be recognized by every publication path.
	if err = writePrivateArtifactJSONFile(path, binding); err != nil {
		return "", err
	}
	view, err := fetchRunArtifact(ctx, coord, binding, "json")
	if err != nil {
		return "", err
	}
	log, err := fetchRunArtifact(ctx, coord, binding, "log")
	if err != nil {
		return "", err
	}
	binding.RunSHA256 = sha256Digest(view)
	binding.LogSHA256 = sha256Digest(log)
	return path, writePrivateArtifactJSONFile(path, binding)
}

func captureDesktopVideo(ctx context.Context, target SSHTarget, outputPath string, duration time.Duration, fps float64) error {
	if isWindowsNativeTarget(target) {
		return captureWindowsDesktopVideo(ctx, target, outputPath, duration, fps)
	}
	if target.TargetOS != targetLinux {
		return Exit(2, "artifacts video currently requires target=linux or native Windows desktop capture")
	}
	if err := rejectWaylandDesktopVideoTarget(ctx, target, "desktop video capture"); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil && filepath.Dir(outputPath) != "." {
		return Exit(2, "create video directory: %v", err)
	}
	file, err := os.Create(outputPath)
	if err != nil {
		return Exit(2, "create video %s: %v", outputPath, err)
	}
	ok := false
	defer func() {
		_ = file.Close()
		if !ok {
			_ = os.Remove(outputPath)
		}
	}()
	if err := runSSHToWriter(ctx, target, desktopVideoRemoteCommand(duration, fps), file); err != nil {
		return Exit(5, "capture video: %v", err)
	}
	ok = true
	return nil
}

func desktopVideoRemoteCommand(duration time.Duration, fps float64) string {
	seconds := strconv.FormatFloat(duration.Seconds(), 'f', 3, 64)
	frameRate := strconv.FormatFloat(fps, 'f', 3, 64)
	return fmt.Sprintf(`set -eu
if [ -f /var/lib/crabbox/desktop.env ]; then . /var/lib/crabbox/desktop.env; fi
if [ "${CRABBOX_DESKTOP_ENV:-xfce}" != "xfce" ]; then
  echo "video capture does not support Wayland desktop envs yet; use an X11 desktop" >&2
  exit 2
fi
export DISPLAY="${DISPLAY:-:99}"
if ! command -v ffmpeg >/dev/null 2>&1; then
  echo "missing ffmpeg; warm a new --desktop lease or install ffmpeg" >&2
  exit 127
fi
if command -v xdpyinfo >/dev/null 2>&1; then
  size="$(xdpyinfo | awk '/dimensions:/{print $2; exit}')"
else
  size=""
fi
if [ -z "$size" ]; then size="1920x1080"; fi
ffmpeg -hide_banner -loglevel error -y -f x11grab -video_size "$size" -framerate %s -i "$DISPLAY" -t %s -pix_fmt yuv420p -an -movflags frag_keyframe+empty_moov -f mp4 -
`, frameRate, seconds)
}

func rejectWaylandDesktopVideoTarget(ctx context.Context, target SSHTarget, command string) error {
	if target.TargetOS != targetLinux {
		return nil
	}
	env, err := probeDesktopEnv(ctx, target)
	if err != nil {
		return nil
	}
	return rejectWaylandDesktopVideoEnv(env, command)
}

func captureWindowsDesktopVideo(ctx context.Context, target SSHTarget, outputPath string, duration time.Duration, fps float64) error {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return Exit(2, "ffmpeg is required to encode Windows desktop video locally; install a trusted ffmpeg package, verify `ffmpeg -version`, and retry: %v", err)
	}
	if out, err := windowsDesktopVideoEncoderCommand(ctx, target, "-version").CombinedOutput(); err != nil {
		return Exit(2, "ffmpeg is on PATH but failed its version probe; run `ffmpeg -version` and repair the installation before retrying: %v: %s", err, tailForError(string(out)))
	}
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil && filepath.Dir(outputPath) != "." {
		return Exit(2, "create video directory: %v", err)
	}
	tempDir, err := os.MkdirTemp("", "crabbox-windows-video-*")
	if err != nil {
		return Exit(2, "create temp video dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()

	zipPath := filepath.Join(tempDir, "frames.zip")
	zipFile, err := os.Create(zipPath)
	if err != nil {
		return Exit(2, "create frame archive: %v", err)
	}
	token := strconv.FormatInt(time.Now().UnixNano(), 36)
	remoteBase := "C:/ProgramData/crabbox"
	remoteRoot := remoteBase + "/cv-" + token
	remoteScript := remoteRoot + "/capture.ps1"
	remoteOutDir := remoteRoot + "/frames"
	remoteZip := remoteRoot + "/frames.zip"
	taskName := "CrabboxVideo-" + token
	frames, intervalMS := windowsDesktopVideoFrameTiming(duration, fps)
	localScript := filepath.Join(tempDir, "capture-windows-video.ps1")
	if err := os.WriteFile(localScript, []byte(windowsDesktopVideoCaptureScript(
		strings.ReplaceAll(remoteOutDir, "/", `\`),
		strings.ReplaceAll(remoteZip, "/", `\`),
		frames,
		intervalMS,
	)), 0o644); err != nil {
		_ = zipFile.Close()
		return Exit(2, "write Windows capture script: %v", err)
	}
	remoteRootPS := strings.ReplaceAll(remoteRoot, "/", `\`)
	if err := runWindowsPowerShellScriptToWriter(ctx, target, windowsInteractiveScheduledTaskPowerShell()+`
Protect-CrabboxInteractiveDirectory `+psQuote(remoteRootPS)+`
`, io.Discard); err != nil {
		_ = zipFile.Close()
		return Exit(5, "prepare protected Windows capture directory: %v", err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = runWindowsPowerShellScriptToWriter(cleanupCtx, target, windowsDesktopVideoCleanupRemoteCommand(
			taskName,
			strings.ReplaceAll(remoteScript, "/", `\`),
			strings.ReplaceAll(remoteOutDir, "/", `\`),
			strings.ReplaceAll(remoteZip, "/", `\`),
			remoteRootPS,
		), io.Discard)
	}()
	if err := copyLocalFileToTarget(ctx, target, localScript, remoteScript); err != nil {
		_ = zipFile.Close()
		return err
	}
	if err := runWindowsPowerShellScriptToWriter(ctx, target, windowsDesktopVideoRemoteCommand(
		taskName,
		strings.ReplaceAll(remoteScript, "/", `\`),
		strings.ReplaceAll(remoteOutDir, "/", `\`),
		strings.ReplaceAll(remoteZip, "/", `\`),
		duration,
	), zipFile); err != nil {
		_ = zipFile.Close()
		return Exit(5, "capture Windows video frames: %v", err)
	}
	if err := zipFile.Close(); err != nil {
		return Exit(2, "close frame archive: %v", err)
	}
	framesDir := filepath.Join(tempDir, "frames")
	if err := os.MkdirAll(framesDir, 0o755); err != nil {
		return Exit(2, "create frames dir: %v", err)
	}
	if err := extractFrameArchive(zipPath, framesDir); err != nil {
		return err
	}
	pattern := filepath.Join(framesDir, "frame-%06d.jpg")
	args := []string{
		"-hide_banner", "-loglevel", "error", "-y",
		"-framerate", strconv.FormatFloat(fps, 'f', 3, 64),
		"-start_number", "0",
		"-i", pattern,
		"-pix_fmt", "yuv420p",
		"-an",
		"-movflags", "+faststart",
		outputPath,
	}
	cmd := windowsDesktopVideoEncoderCommand(ctx, target, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(outputPath)
		return Exit(5, "encode Windows video: %v: %s", err, tailForError(string(out)))
	}
	return nil
}

func windowsDesktopVideoEncoderCommand(ctx context.Context, target SSHTarget, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	applyTargetChildEnvironment(cmd, target)
	return cmd
}

func copyLocalFileToTarget(ctx context.Context, target SSHTarget, localPath, remotePath string) (err error) {
	session, err := newSSHTransportSession(ctx, target, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, session.Close()) }()
	handle := pondMeshExecCommand(ctx, target, "scp", resolvedSCPUploadArgs(session, target, localPath, remotePath)...)
	applyNativeSSHChildEnvironment(handle.cmd)
	var output bytes.Buffer
	handle.cmd.Stdout = &output
	handle.cmd.Stderr = &output
	err = handle.Start()
	if err == nil {
		err = handle.Wait()
	}
	if err != nil {
		return Exit(5, "copy %s to target: %v: %s", filepath.Base(localPath), err, strings.TrimSpace(redactSSHTransportDiagnostic(target, output.String())))
	}
	return nil
}

func extractFrameArchive(zipPath, framesDir string) error {
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return Exit(5, "read frame archive: %v", err)
	}
	defer func() { _ = reader.Close() }()
	count := 0
	for _, file := range reader.File {
		name := filepath.Base(file.Name)
		if !strings.HasPrefix(name, "frame-") || !strings.HasSuffix(strings.ToLower(name), ".jpg") {
			continue
		}
		src, err := file.Open()
		if err != nil {
			return Exit(5, "open frame %s: %v", name, err)
		}
		dstPath := filepath.Join(framesDir, name)
		dst, err := os.Create(dstPath)
		if err != nil {
			_ = src.Close()
			return Exit(2, "create frame %s: %v", name, err)
		}
		_, copyErr := io.Copy(dst, src)
		closeErr := dst.Close()
		_ = src.Close()
		if copyErr != nil {
			return Exit(2, "write frame %s: %v", name, copyErr)
		}
		if closeErr != nil {
			return Exit(2, "close frame %s: %v", name, closeErr)
		}
		count++
	}
	if count == 0 {
		return Exit(5, "frame archive contained no frames")
	}
	return nil
}

func windowsDesktopVideoFrameTiming(duration time.Duration, fps float64) (int, int) {
	frames := int(duration.Seconds()*fps + 0.999)
	if frames < 1 {
		frames = 1
	}
	intervalMS := int(1000 / fps)
	if intervalMS < 1 {
		intervalMS = 1
	}
	return frames, intervalMS
}

func windowsDesktopVideoCaptureScript(outDir, zipPath string, frames, intervalMS int) string {
	return fmt.Sprintf(`$OutDir = %s
$Zip = %s
$ErrorPath = $Zip + ".error"
$Frames = %d
$IntervalMS = %d
$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"
try {
  Add-Type -AssemblyName System.Windows.Forms
  Add-Type -AssemblyName System.Drawing
  New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
  $bounds = [System.Windows.Forms.Screen]::PrimaryScreen.Bounds
  $start = [DateTime]::UtcNow
  for ($i = 0; $i -lt $Frames; $i++) {
    $bitmap = New-Object System.Drawing.Bitmap $bounds.Width, $bounds.Height
    $graphics = [System.Drawing.Graphics]::FromImage($bitmap)
    try {
      $graphics.CopyFromScreen($bounds.Location, [System.Drawing.Point]::Empty, $bounds.Size)
      $path = Join-Path $OutDir ("frame-{0:D6}.jpg" -f $i)
      $bitmap.Save($path, [System.Drawing.Imaging.ImageFormat]::Jpeg)
    } finally {
      $graphics.Dispose()
      $bitmap.Dispose()
    }
    $target = $start.AddMilliseconds(($i + 1) * $IntervalMS)
    $remaining = [int](($target - [DateTime]::UtcNow).TotalMilliseconds)
    if ($remaining -gt 0) { Start-Sleep -Milliseconds $remaining }
  }
  Compress-Archive -Path (Join-Path $OutDir "frame-*.jpg") -DestinationPath $Zip -Force
  Set-Content -LiteralPath ($Zip + ".done") -Value "ok"
} catch {
  [IO.File]::WriteAllText($ErrorPath, $_.Exception.ToString(), [Text.UTF8Encoding]::new($false))
  throw
}
`, psQuote(outDir), psQuote(zipPath), frames, intervalMS)
}

func windowsDesktopVideoRemoteCommand(taskName, remoteScript, remoteOutDir, remoteZip string, duration time.Duration) string {
	return `$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"
$base = "C:\ProgramData\crabbox"
` +
		windowsInteractiveScheduledTaskPowerShell() + "\n" +
		windowsDesktopVideoRemoteBody(taskName, remoteScript, remoteOutDir, remoteZip, duration)
}

func windowsDesktopVideoRemoteBody(taskName, remoteScript, remoteOutDir, remoteZip string, duration time.Duration) string {
	return fmt.Sprintf(`$taskName = %s
$outDir = %s
$zip = %s
$done = $zip + ".done"
$captureError = $zip + ".error"
$script = %s
$captured = $false
$script:CrabboxInteractiveTaskLimitMinutes = %d
try {
  $arguments = '-NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -File "' + $script + '"'
  Register-CrabboxInteractiveTask $taskName "powershell.exe" $arguments
  Start-CrabboxInteractiveTask $taskName
  $deadline = (Get-Date).AddSeconds(%d)
  while ((Get-Date) -lt $deadline) {
    if (Test-Path -LiteralPath $captureError) {
      throw ("interactive video capture failed: " + (Get-Content -Raw -LiteralPath $captureError))
    }
    if ((Test-Path -LiteralPath $done) -and (Test-Path -LiteralPath $zip)) {
      $stream = [IO.File]::Open($zip, [IO.FileMode]::Open, [IO.FileAccess]::Read, [IO.FileShare]::Read)
      try {
        $buffer = New-Object byte[] 1048576
        while (($read = $stream.Read($buffer, 0, $buffer.Length)) -gt 0) {
          [Console]::OpenStandardOutput().Write($buffer, 0, $read)
        }
      } finally {
        $stream.Dispose()
      }
      $captured = $true
      break
    }
    Start-Sleep -Milliseconds 250
  }
  if (-not $captured) {
    throw "scheduled interactive video did not produce output"
  }
} finally {
  Remove-CrabboxInteractiveTask $taskName
  Remove-Item -Recurse -Force -LiteralPath $outDir -ErrorAction SilentlyContinue
  Remove-Item -Force -LiteralPath $zip, $done, $captureError, $script -ErrorAction SilentlyContinue
}
`, psQuote(taskName), psQuote(remoteOutDir), psQuote(remoteZip), psQuote(remoteScript), int(duration.Minutes())+5, int(duration.Seconds())+120)
}

func windowsDesktopVideoCleanupRemoteCommand(taskName, remoteScript, remoteOutDir, remoteZip, remoteRoot string) string {
	return fmt.Sprintf(`& schtasks.exe /Delete /TN %s /F 2>$null | Out-Null
Remove-Item -Recurse -Force -LiteralPath %s -ErrorAction SilentlyContinue
Remove-Item -Force -LiteralPath %s, (%s + ".done"), (%s + ".error"), %s -ErrorAction SilentlyContinue
Remove-Item -Recurse -Force -LiteralPath %s -ErrorAction SilentlyContinue
`, psQuote(taskName), psQuote(remoteOutDir), psQuote(remoteZip), psQuote(remoteZip), psQuote(remoteZip), psQuote(remoteScript), psQuote(remoteRoot))
}
