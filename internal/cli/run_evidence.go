package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"strings"
)

// A line with an unfinished multiline credential stays private through EOF.
// If an undecidable record exceeds the bound, omit the rest of that stream.
const maxRunEvidenceRecord = 256 << 10

const evidenceCredentialName = `(?:authorization|proxy-authorization|x-api-key|x-(?:amz|goog)-security-token|api[-_]?(?:key|token|secret)|auth[-_]?key|access[-_]?token|refresh[-_]?token|id[-_]?token|client[-_]?secret|secret[-_]?access[-_]?key|credentials?|private[-_]?key|secret|session[-_]?token|token|password|(?:set[-_]?)?cookie)`

var multilineEvidenceStart = regexp.MustCompile(`(?i)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----|(?:bearer|basic|authorization|proxy-authorization)\s*:?\s*$`)
var evidenceJSONKeyOnly = regexp.MustCompile(`(?i)"` + evidenceCredentialName + `"\s*$`)
var evidenceJSONField = regexp.MustCompile(`(?i)"` + evidenceCredentialName + `"\s*:\s*`)
var evidenceCookieHeader = regexp.MustCompile(`(?im)\b(?:set-cookie|cookie)\s*:[^\r\n]*`)

// Decode exactly one JSON value. A credential field can contain a whole object,
// an array, or a number. On an incomplete value, withhold its remaining bytes.
func scanEvidenceJSONFields(source string, visit func(int, int)) bool {
	for offset := 0; offset < len(source); {
		key := evidenceJSONField.FindStringIndex(source[offset:])
		if key == nil {
			break
		}
		start := offset + key[1]
		if strings.HasPrefix(source[start:], diagnosticRedaction) {
			offset = start + len(diagnosticRedaction)
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(source[start:]))
		var value json.RawMessage
		complete := decoder.Decode(&value) == nil
		end := len(source)
		if complete {
			end = start + int(decoder.InputOffset())
		}
		if visit != nil {
			if start < end && source[start] == '"' {
				valueEnd := end
				if complete {
					valueEnd--
				}
				visit(start+1, valueEnd)
			} else {
				visit(start, end)
			}
		}
		if !complete {
			return false
		}
		offset = end
	}
	return true
}

func scrubRunEvidenceText(source string, secrets []string) string {
	return redactDiagnosticText(source, normalizedDiagnosticSecrets(secrets), true)
}

type runEvidenceWriter struct {
	dst       io.Writer
	secrets   []string
	pending   []byte
	multiline bool
	omitted   bool
	folded    bool
}

func newRunEvidenceWriter(dst io.Writer, secrets []string) *runEvidenceWriter {
	parts := append([]string(nil), secrets...)
	for _, secret := range secrets {
		if strings.ContainsAny(secret, "\r\n") {
			parts = append(parts, strings.FieldsFunc(secret, func(r rune) bool { return r == '\n' || r == '\r' })...)
		}
	}
	return &runEvidenceWriter{dst: dst, secrets: normalizedDiagnosticSecrets(parts)}
}

func (w *runEvidenceWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) != 0 && !w.omitted {
		end := len(p)
		if !w.multiline {
			if i := bytes.IndexByte(p, '\n'); i >= 0 {
				end = i + 1
			}
		}
		if len(w.pending)+end > maxRunEvidenceRecord {
			w.pending = nil
			w.omitted = true
			_, err := io.WriteString(w.dst, "[redacted: oversized output record; stream omitted]\n")
			return n, err
		}
		w.pending = append(w.pending, p[:end]...)
		p = p[end:]
		if !w.multiline && w.pending[len(w.pending)-1] == '\n' {
			complete := scanEvidenceJSONFields(string(w.pending), nil)
			if !complete || multilineEvidenceStart.Match(bytes.TrimSpace(w.pending)) || evidenceJSONKeyOnly.Match(bytes.TrimSpace(w.pending)) {
				w.multiline = true
			} else if err := w.flush(); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}

func (w *runEvidenceWriter) flush() error {
	if w == nil || len(w.pending) == 0 {
		return nil
	}
	source := string(w.pending)
	w.pending = w.pending[:0]
	folded := w.folded && (source[0] == ' ' || source[0] == '\t')
	w.folded = folded || diagnosticAuthorizationHeaderPattern.MatchString(source) || evidenceCookieHeader.MatchString(source)
	safe := scrubRunEvidenceText(source, w.secrets)
	if w.multiline {
		// An opening credential header, split JSON member or incomplete key can
		// consume later lines. No safe delimiter was established before EOF.
		safe = "[redacted: multiline credential record]\n"
	}
	if folded {
		safe = diagnosticRedaction
		if strings.HasSuffix(source, "\n") {
			safe += "\n"
		}
	}
	_, err := io.WriteString(w.dst, safe)
	return err
}

func runEnvironmentSecrets(envs ...map[string]string) []string {
	var secrets []string
	for _, env := range envs {
		// Forwarded variables can carry credentials under arbitrary names.
		for name, value := range env {
			// These public CI mode flags would otherwise mask every matching digit in timings.
			if name == "CI" && (value == "1" || value == "0" || value == "true" || value == "false") {
				continue
			}
			secrets = append(secrets, value)
		}
	}
	return normalizedDiagnosticSecrets(secrets)
}

func scrubRunResults(results *TestResultSummary, secrets []string) {
	if results == nil {
		return
	}
	clean := func(s string) string { return scrubRunEvidenceText(s, secrets) }
	results.Format = "junit"
	for i, file := range results.Files {
		results.Files[i] = clean(file)
	}
	for i := range results.Failed {
		f := &results.Failed[i]
		if f.Kind != "failure" && f.Kind != "error" {
			f.Kind = "failure"
		}
		f.Suite = clean(f.Suite)
		f.Name = clean(f.Name)
		f.Classname = clean(f.Classname)
		f.File = clean(f.File)
		f.Message = clean(f.Message)
		f.Type = clean(f.Type)
	}
}

func workloadCategory(command []string) string {
	if len(command) > 0 && (command[0] == "--script" || command[0] == "--script-stdin") {
		return "script"
	}
	for _, arg := range command[:min(3, len(command))] {
		switch arg {
		case "test", "build", "lint":
			return arg
		}
	}
	return "command"
}

func matchesRunCommand(run CoordinatorRun, argv []string) bool {
	return len(run.Command) == 1 && run.Command[0] == workloadCategory(argv) && run.CommandSHA256 == commandSHA256(argv)
}

func validWorkloadCategory(value string) bool {
	switch value {
	case "test", "lint", "build", "script", "command":
		return true
	}
	return false
}

// Custom lease aliases are free-form. Bind their exact value without copying
// the alias to the operational row or terminal receipt.
func runEvidenceLeaseSlug(id, slug string) string {
	if slug == "" || slug == NewLeaseSlug(id) {
		return slug
	}
	return sha256Digest([]byte(slug))
}
