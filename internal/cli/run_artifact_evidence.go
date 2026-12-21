package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const runArtifactBindingFile = "run-evidence-binding.json"

type runArtifactBinding struct {
	RunSHA256   string `json:"runSHA256,omitempty"`
	LogSHA256   string `json:"logSHA256,omitempty"`
	RunID       string `json:"runId"`
	LeaseID     string `json:"leaseId"`
	Coordinator string `json:"coordinatorReference"`
}

var evidenceRunIDPattern = regexp.MustCompile(`^run_(?:[a-f0-9]{12}|[a-f0-9]{32})$`)

func validArtifactEvidenceRunID(id string) bool { return evidenceRunIDPattern.MatchString(id) }

func validateUnboundArtifactMetadata(data []byte) error {
	var meta map[string]json.RawMessage
	if len(data) > 256<<10 || json.Unmarshal(data, &meta) != nil || meta == nil {
		return Exit(2, "cannot establish artifact metadata scope")
	}
	for key := range meta {
		if strings.EqualFold(key, "runId") {
			return Exit(2, "recollect the run bundle before publishing")
		}
	}
	return nil
}

func artifactRunBinding(root *os.Root, files []artifactFile) (runArtifactBinding, bool, error) {
	var binding runArtifactBinding
	var marker, evidence bool
	for _, file := range files {
		switch file.Name {
		case runArtifactBindingFile:
			marker = true
		case "run.json", "logs.txt":
			evidence = true
		}
	}
	if !marker && !evidence {
		return binding, false, nil
	}
	if !marker {
		return binding, true, Exit(2, "recollect the run bundle with an evidence-aware coordinator")
	}
	f, err := openArtifactRootReadOnly(root, runArtifactBindingFile)
	if err != nil {
		return binding, true, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return binding, true, err
	}
	if len(data) > 4096 || json.Unmarshal(data, &binding) != nil || !validArtifactEvidenceRunID(binding.RunID) || !IsCanonicalLeaseID(binding.LeaseID) {
		return binding, true, Exit(2, "invalid run evidence binding")
	}
	return binding, true, nil
}

func fetchRunArtifact(ctx context.Context, coord *CoordinatorClient, binding runArtifactBinding, suffix string) ([]byte, error) {
	var remote bytes.Buffer
	if err := coord.doRead(ctx, "/v1/runs/"+binding.RunID+"/export."+suffix, &remote); err != nil {
		return nil, err
	}
	if suffix == "json" {
		var view struct {
			CoordinatorRun
			EvidenceExport int `json:"evidenceExport"`
		}
		if json.Unmarshal(remote.Bytes(), &view) != nil || view.ID != binding.RunID || view.LeaseID != binding.LeaseID || view.EvidenceExport != 1 {
			return nil, Exit(2, "coordinator export does not match the selected run and lease")
		}
	}
	return remote.Bytes(), nil
}

func publishRunEvidenceReferences(ctx context.Context, root *os.Root, coord *CoordinatorClient, opts artifactPublishOptions, binding runArtifactBinding) ([]artifactFile, string, string, error) {
	if coord == nil || coordinatorHistoryReference(coord.BaseURL) != binding.Coordinator || opts.Storage != "broker" {
		return nil, "", "", Exit(2, "run evidence requires the initiating coordinator")
	}
	if opts.PR > 0 && !opts.NoComment {
		return nil, "", "", Exit(2, "run evidence publication requires explicit run readers")
	}
	base, err := url.Parse(coord.BaseURL)
	if err != nil || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, "", "", Exit(2, "invalid run evidence coordinator URL")
	}
	prefix := "/v1/runs/" + binding.RunID + "/export."
	var published []artifactFile
	for _, entry := range []struct{ name, suffix, kind, digest string }{{"run.json", "json", "run", binding.RunSHA256}, {"logs.txt", "log", "logs", binding.LogSHA256}} {
		if !validSHA256Digest(entry.digest) {
			return nil, "", "", Exit(2, "recollect this incomplete run evidence reference")
		}
		data, err := fetchRunArtifact(ctx, coord, binding, entry.suffix)
		if err != nil {
			return nil, "", "", err
		}
		if sha256Digest(data) != entry.digest {
			return nil, "", "", Exit(2, "recollect the current run evidence before publishing")
		}
		file := validatedArtifactData(artifactFile{Name: entry.name, Path: entry.name, Kind: entry.kind}, data)
		file.URL = strings.TrimRight(coord.BaseURL, "/") + prefix + entry.suffix
		published = append(published, file)
	}
	opts.Storage, opts.Prefix, opts.Bucket, opts.BaseURL = "run-readers", "", "", ""
	var manifestPath string
	if !opts.NoManifest {
		manifestPath, _, err = writeArtifactManifest(root, opts, published)
		if err != nil {
			return nil, "", "", err
		}
	}
	body := artifactTemplateMarkdown("", "", "", "", published)
	if err = writePrivateArtifactBundleFile(root, "published-artifacts.md", []byte(body)); err != nil {
		return nil, "", "", err
	}
	return published, filepath.Join(opts.Directory, "published-artifacts.md"), manifestPath, nil
}

func runEvidenceDownloadClient(ctx context.Context, req *http.Request) (*http.Client, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	coord, ok, err := newCoordinatorClient(cfg)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, Exit(2, "run evidence requires a configured coordinator")
	}
	suffix := strings.TrimPrefix(req.URL.String(), strings.TrimRight(coord.BaseURL, "/")+"/v1/runs/")
	id, action, found := strings.Cut(suffix, "/")
	if !found || !validArtifactEvidenceRunID(id) || (action != "export.json" && action != "export.log") {
		return nil, Exit(2, "run evidence URL does not match the configured coordinator")
	}
	if err := coord.addRequestHeaders(ctx, req.Header); err != nil {
		return nil, err
	}
	client := coord.secureHTTPClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client, nil
}
