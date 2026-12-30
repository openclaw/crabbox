package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestRunEvidenceStreamBoundaries(t *testing.T) {
	raw := "first\nopaque.example\nAuthorization: Basic userpass\n more-auth\nlast\n-----BEGIN PRIVATE KEY-----\nkey material\n-----END PRIVATE KEY-----\n"
	for _, step := range []int{1, 5, len(raw)} {
		var dst bytes.Buffer
		w := newRunEvidenceWriter(&dst, []string{"opaque.example"})
		for i := 0; i < len(raw); i += step {
			if _, err := io.WriteString(w, raw[i:min(i+step, len(raw))]); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.flush(); err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{"opaque", "userpass", "more-auth", "key material"} {
			if strings.Contains(dst.String(), s) {
				t.Fatalf("retained %q at step %d", s, step)
			}
		}
		if !strings.Contains(dst.String(), "last\n") {
			t.Fatal("missing safe output")
		}
	}
}

func TestRunEvidenceOmissionPreservesOriginalDigest(t *testing.T) {
	raw := strings.Repeat("x", maxRunEvidenceRecord+1) + "opaque\n"
	var b runLogBuffer
	w := newRunEvidenceWriter(&b, nil)
	_, err := io.WriteString(io.MultiWriter(originalRunLogWriter{&b}, w), raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = w.flush(); err != nil {
		t.Fatal(err)
	}
	s := b.Snapshot()
	if !s.Truncated || s.FullSHA256 != sha256Digest([]byte(raw)) || strings.Contains(s.Log, "opaque") {
		t.Fatal("incorrect omission binding")
	}
}

func TestArtifactEvidenceRunIDGrammar(t *testing.T) {
	for _, id := range []string{"run_0123456789ab", "run_0123456789abcdef0123456789abcdef"} {
		if !validArtifactEvidenceRunID(id) {
			t.Fatal(id)
		}
	}
	for _, id := range []string{"run_missing", "run_0123456789ab/other", "run_0123456789ab?token=x"} {
		if validArtifactEvidenceRunID(id) {
			t.Fatal(id)
		}
	}
}

func TestRunEvidenceFoldedHeaderAndForwardedValue(t *testing.T) {
	var dst bytes.Buffer
	w := newRunEvidenceWriter(&dst, runEnvironmentSecrets(map[string]string{"CUSTOM_OPTION": "synthetic-opaque"}))
	for _, line := range []string{"synthetic-", "opaque\nAuthorization:\n", " credential-continuation\n"} {
		if _, err := io.WriteString(w, line); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.flush(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dst.String(), "synthetic") || strings.Contains(dst.String(), "continuation") {
		t.Fatal("retained sensitive output")
	}
}

func TestRunEvidenceStructuredValues(t *testing.T) {
	var dst bytes.Buffer
	w := newRunEvidenceWriter(&dst, nil)
	_, _ = io.WriteString(w, "starting\n"+`{"credentials":{"label":"private-value","nested":[1,2]},"status":"ready","token":12345}`+"\nCookie: session=private-cookie\nfinished\n")
	if err := w.flush(); err != nil {
		t.Fatal(err)
	}
	got := dst.String()
	for _, hidden := range []string{"private-value", "12345", "private-cookie"} {
		if strings.Contains(got, hidden) {
			t.Fatalf("retained %q", hidden)
		}
	}
	for _, safe := range []string{"starting", "ready", "finished"} {
		if !strings.Contains(got, safe) {
			t.Fatalf("lost %q", safe)
		}
	}
}

func TestRecordedProofRequiresAuthorizedHistoryRead(t *testing.T) {
	id := "run_0123456789ab"
	proof, err := renderRunProof(proofRenderInput{HistorySource: "coordinator", RunID: id, Command: "synthetic-argument", LogExcerpt: "sample-output", ActionsURL: "https://example.test/private"})
	if err != nil || !strings.Contains(proof, id) || strings.Contains(proof, "private") || strings.Contains(proof, "sample-output") || strings.Contains(proof, "synthetic-argument") {
		t.Fatal("unexpected history proof")
	}
}

func TestRunEvidencePublicCIFlag(t *testing.T) {
	for _, tc := range []struct {
		env       map[string]string
		message   string
		unchanged bool
	}{
		{map[string]string{"CI": "1"}, "81.2s", true},
		{map[string]string{"CI": "custom-value"}, "custom-value", false},
		{map[string]string{"CI": "1", "CUSTOM": "1"}, "81.2s", false},
	} {
		clean := RedactDiagnosticSecrets(tc.message, runEnvironmentSecrets(tc.env)...)
		if (clean == tc.message) != tc.unchanged {
			t.Errorf("unexpected redaction for %q: %q", tc.message, clean)
		}
	}
}

func TestRunEvidenceScrubsJUnitFields(t *testing.T) {
	const value = "synthetic-forwarded-value"
	result := &TestResultSummary{
		Format: "junit", Files: []string{"reports/" + value + ".xml"}, Tests: 2, Failures: 1,
		Failed: []TestFailure{{Kind: "failure", Suite: value, Name: "safe name", Classname: value, File: value, Message: "Cookie: token=" + value, Type: value}},
	}
	scrubRunResults(result, []string{value})
	encoded, err := json.Marshal(result)
	if err != nil || bytes.Contains(encoded, []byte(value)) || result.Failed[0].Name != "safe name" || result.Tests != 2 || result.Failures != 1 {
		t.Fatal("expected scrubbed JUnit details with original counts and safe names")
	}
}
