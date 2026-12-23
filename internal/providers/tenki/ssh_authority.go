package tenki

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
	tenkiproto "github.com/openclaw/crabbox/internal/providers/tenki/proto"
	"golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"
)

const tenkiProductionAPI = "https://api.luxor.ai"
const tenkiLegacyProductionAPI = "https://api.tenki.cloud"
const tenkiSSHAuthorityService = "/tenki.sandbox.v1.SSHGatewayClientService/"

var tenkiGatewayIdentity = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

var tenkiCLIVersion = regexp.MustCompile(`(?m)^\s*(?:(?:\S+ )?version |(?:tenki|luxor)\S* )?(?:v?(\d+)\.(\d+)\.\d+(?:[-+][^\s,]*)?|dev)(?:\s*$|,|\s+\()`)

type tenkiCredentialContext struct {
	key      string
	endpoint *url.URL
}

// envPrefix is empty for CLIs from before the Luxor rebrand, which read only
// TENKI_* and ~/.config/tenki. The executable name cannot tell them apart.
type tenkiCLIGeneration struct {
	envPrefix string
	api       string
}

func tenkiCLIGenerationFor(result core.LocalCommandResult) (tenkiCLIGeneration, error) {
	match := tenkiCLIVersion.FindStringSubmatch(result.Stdout)
	if match == nil {
		match = tenkiCLIVersion.FindStringSubmatch(result.Stderr)
	}
	if match == nil {
		return tenkiCLIGeneration{}, core.Exit(5, "cannot tell which credentials the Luxor CLI uses: its --version output has no recognized version; update the CLI, or have a custom wrapper forward the native --version output")
	}
	major, majorErr := strconv.Atoi(match[1])
	minor, minorErr := strconv.Atoi(match[2])
	switch {
	case majorErr != nil || minorErr != nil || major > 2 || (major == 2 && minor >= 13):
		return tenkiCLIGeneration{envPrefix: "LUXOR_", api: tenkiProductionAPI}, nil
	case major == 2 && minor == 12:
		return tenkiCLIGeneration{envPrefix: "LUXORAI_", api: tenkiProductionAPI}, nil
	case major == 2 && minor >= 10:
		return tenkiCLIGeneration{envPrefix: "LUXORAI_", api: tenkiLegacyProductionAPI}, nil
	default:
		return tenkiCLIGeneration{api: tenkiLegacyProductionAPI}, nil
	}
}

func (g tenkiCLIGeneration) rebranded() bool { return g.envPrefix != "" }

func (g tenkiCLIGeneration) keyRemedy() string {
	if !g.rebranded() {
		return "run the CLI's onboard command or set TENKI_API_KEY"
	}
	return "run the CLI's onboard command or set " + g.envPrefix + "API_KEY"
}

func (g tenkiCLIGeneration) primaryEnv(name string) string {
	if !g.rebranded() {
		return ""
	}
	value := os.Getenv(g.envPrefix + name)
	trimmed := strings.TrimSpace(value)
	// LUXOR_API_KEY also names the unrelated Luxor mining pool key.
	if trimmed == "" || (g.envPrefix+name == "LUXOR_API_KEY" && !tenkiAPIKey(trimmed)) {
		return ""
	}
	return value
}

func (g tenkiCLIGeneration) env(name string) string {
	if value := g.primaryEnv(name); value != "" {
		return value
	}
	return os.Getenv("TENKI_" + name)
}

func (g tenkiCLIGeneration) configDir(configRoot string) string {
	if !g.rebranded() {
		return filepath.Join(configRoot, "tenki")
	}
	return tenkiNativeConfigDir(configRoot)
}

func (g tenkiCLIGeneration) credentials(storedKey, storedEndpoint string) (key, endpoint string) {
	key, endpoint = storedKey, storedEndpoint
	if !g.rebranded() {
		auth, authSet := os.LookupEnv("TENKI_AUTH_TOKEN")
		if authSet {
			key = auth
		}
		if apiKey := strings.TrimSpace(os.Getenv("TENKI_API_KEY")); auth == "" && apiKey != "" {
			key = apiKey
		}
		if value, set := os.LookupEnv("TENKI_API_ENDPOINT"); set {
			endpoint = value
		}
		return key, endpoint
	}
	for _, value := range []string{g.primaryEnv("AUTH_TOKEN"), g.primaryEnv("API_KEY"), os.Getenv("TENKI_AUTH_TOKEN"), os.Getenv("TENKI_API_KEY")} {
		if strings.TrimSpace(value) != "" {
			key = value
			break
		}
	}
	if value := g.env("API_ENDPOINT"); strings.TrimSpace(value) != "" {
		endpoint = value
	}
	return key, endpoint
}

func (b *tenkiBackend) nativeCredentialContext(ctx context.Context, cfg core.Config) (tenkiCredentialContext, error) {
	result, err := b.runTenki(ctx, []string{"--version"}, nil, nil)
	if err != nil {
		return tenkiCredentialContext{}, fmt.Errorf("identify Luxor CLI version: %w", err)
	}
	cli, err := tenkiCLIGenerationFor(result)
	if err != nil {
		return tenkiCredentialContext{}, err
	}
	return tenkiNativeCredentialContext(cfg, cli)
}

// Read the native CLI's credential context as a pair. In particular, SDK
// environment defaults differ from the CLI, and must not redirect this key.
func tenkiNativeCredentialContext(cfg core.Config, cli tenkiCLIGeneration) (tenkiCredentialContext, error) {
	var stored struct {
		Token    string `yaml:"auth_token"`
		Endpoint string `yaml:"api_endpoint"`
	}
	name := cli.env("CONFIG_FILE")
	if name == "" {
		name = "config.yaml"
	}
	if name == "." || name == ".." || strings.ContainsAny(name, "/\\\r\n\x00") {
		return tenkiCredentialContext{}, core.Exit(2, "%sCONFIG_FILE must be a filename inside the CLI config directory", core.Blank(cli.envPrefix, "TENKI_"))
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return tenkiCredentialContext{}, fmt.Errorf("resolve Luxor config directory: %w", err)
	}
	file, err := os.Open(filepath.Join(cli.configDir(filepath.Join(home, ".config")), name))
	if err == nil {
		defer file.Close()
		data, readErr := io.ReadAll(io.LimitReader(file, 1<<20+1))
		if readErr != nil || len(data) > 1<<20 || yaml.Unmarshal(data, &stored) != nil {
			return tenkiCredentialContext{}, core.Exit(2, "cannot decode Luxor credential config")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return tenkiCredentialContext{}, core.Exit(2, "cannot read Luxor credential config")
	}

	key, endpoint := cli.credentials(stored.Token, stored.Endpoint)
	key = strings.TrimSpace(key)
	if !tenkiAPIKey(key) || strings.ContainsAny(key, " \t\r\n") {
		return tenkiCredentialContext{}, core.Exit(3, "Luxor SSH authority requires a workspace API key; %s", cli.keyRemedy())
	}
	if cfg.Tenki.Endpoint != "" {
		endpoint = cfg.Tenki.Endpoint
	}
	if endpoint == "" {
		endpoint = cli.api
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return tenkiCredentialContext{}, core.Exit(2, "Luxor SSH authority requires an HTTPS API endpoint without userinfo, query, or fragment")
	}
	return tenkiCredentialContext{key: key, endpoint: parsed}, nil
}

func tenkiAPIKey(key string) bool {
	return strings.HasPrefix(key, "lx_") || strings.HasPrefix(key, "tk_")
}

// tenkiNativeConfigDir resolves the directory the CLI would read without
// performing its one-time ~/.config/tenki -> ~/.config/luxor migration. A
// pending migration copies the legacy directory, so reading it is equivalent.
func tenkiNativeConfigDir(configRoot string) string {
	dir := filepath.Join(configRoot, "luxor")
	legacy := filepath.Join(configRoot, "tenki")
	if !tenkiIsDir(legacy) || tenkiPathExists(filepath.Join(dir, ".migrated-from-tenki")) {
		return dir
	}
	if !tenkiIsDir(dir) || (!tenkiPathExists(filepath.Join(dir, "config.yaml")) && tenkiPathExists(filepath.Join(legacy, "config.yaml"))) {
		return legacy
	}
	return dir
}

func tenkiIsDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func tenkiPathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func tenkiCommandGateway(output tenkiSSHCommandOutput) (*url.URL, error) {
	words, err := splitTenkiShellWords(output.ProxyCommand)
	if err != nil {
		return nil, core.Exit(5, "cannot parse Luxor SSH gateway command")
	}
	var gateway, session string
	seen := map[string]bool{}
	for i := 0; i < len(words); i++ {
		name, value, equal := strings.Cut(words[i], "=")
		if name != "--gateway" && name != "--session" {
			continue
		}
		if seen[name] {
			return nil, core.Exit(5, "Luxor SSH gateway command repeats an identity option")
		}
		seen[name] = true
		if !equal {
			i++
			if i == len(words) {
				return nil, core.Exit(5, "Luxor SSH gateway command is missing an identity value")
			}
			value = words[i]
		}
		if name == "--gateway" {
			gateway = value
		} else {
			session = value
		}
	}
	parsed, err := url.Parse(gateway)
	if session != output.SessionID || err != nil || parsed.Scheme != "wss" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, core.Exit(5, "Luxor CLI must expose the exact session and a secure SSH gateway; update the Luxor CLI")
	}
	return parsed, nil
}

func tenkiGatewayAuthority(gateway *url.URL, sessionID string, records []*tenkiproto.ActiveSSHGateway) (string, []string, error) {
	var selected string
	identities := map[string]bool{}
	for _, record := range records {
		if !record.GetHealthy() {
			continue
		}
		id := record.GetGatewayId()
		if !tenkiGatewayIdentity.MatchString(id) {
			return "", nil, core.Exit(5, "Luxor returned an invalid SSH gateway identity")
		}
		endpoint, err := url.Parse(record.GetWsBridgeEndpoint())
		if err != nil {
			continue
		}
		if endpoint.Scheme == "https" || endpoint.Scheme == "" {
			endpoint.Scheme = "wss"
		}
		if endpoint.Scheme != "wss" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
			continue
		}
		identities[id] = true
		// The published SDK appends this exact session path to the advertised
		// bridge. A matching hostname alone cannot bind a different route.
		endpoint.Path = path.Join(strings.TrimRight(endpoint.Path, "/"), "v1", "ssh", sessionID)
		endpoint.RawPath = ""
		if endpoint.String() != gateway.String() {
			continue
		}
		if selected != "" {
			return "", nil, core.Exit(5, "Luxor SSH gateway identity is ambiguous")
		}
		selected = id
	}
	if selected == "" {
		return "", nil, core.Exit(5, "Luxor SSH gateway is not bound by authenticated discovery")
	}
	hosts := make([]string, 0, len(identities))
	for id := range identities {
		hosts = append(hosts, id)
	}
	sort.Strings(hosts)
	return selected, hosts, nil
}

func (b *tenkiBackend) prepareSSHAuthority(ctx context.Context, cfg core.Config, output tenkiSSHCommandOutput) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if reported := strings.TrimSpace(output.KnownHostsFile); reported != "" {
		return reported, "", nil
	}
	credential, err := b.nativeCredentialContext(ctx, cfg)
	if err != nil {
		return "", "", err
	}
	gateway, err := tenkiCommandGateway(output)
	if err != nil {
		return "", "", err
	}
	certFile, err := os.Open(output.CertificateFile)
	if err != nil {
		return "", "", core.Exit(5, "cannot read the Luxor-issued client certificate")
	}
	certData, readErr := io.ReadAll(io.LimitReader(certFile, 1<<20+1))
	closeErr := certFile.Close()
	if readErr != nil || closeErr != nil || len(certData) > 1<<20 {
		return "", "", core.Exit(5, "cannot read the Luxor-issued client certificate")
	}
	key, _, _, rest, err := ssh.ParseAuthorizedKey(certData)
	cert, ok := key.(*ssh.Certificate)
	if err != nil || !ok || cert.CertType != ssh.UserCert || len(strings.TrimSpace(string(rest))) != 0 {
		return "", "", core.Exit(5, "Luxor CLI did not supply a single SSH user certificate")
	}
	client := b.rt.HTTP
	if client == nil {
		client = &http.Client{}
	}
	client = shared.SecureHTTPClient(client, credential.endpoint, func(*url.URL) error {
		return errors.New("Luxor SSH authority redirect left its credential origin")
	})
	base := strings.TrimRight(credential.endpoint.String(), "/") + tenkiSSHAuthorityService
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	issuer := connect.NewClient[tenkiproto.IssueSandboxSSHCertRequest, tenkiproto.IssueSandboxSSHCertResponse](client, base+"IssueSandboxSSHCert", connect.WithGRPC(), connect.WithReadMaxBytes(1<<20))
	request := connect.NewRequest(&tenkiproto.IssueSandboxSSHCertRequest{SessionId: output.SessionID, PublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(cert.Key)))})
	request.Header().Set("Authorization", "Bearer "+credential.key)
	issued, err := issuer.CallUnary(ctx, request)
	if err != nil {
		return "", "", tenkiAuthorityRequestError(ctx, "certificate authority", err)
	}
	ca, _, options, trailing, err := ssh.ParseAuthorizedKey([]byte(issued.Msg.GetCaPub()))
	_, certificateCA := ca.(*ssh.Certificate)
	if err != nil || certificateCA || len(options) != 0 || len(strings.TrimSpace(string(trailing))) != 0 {
		return "", "", core.Exit(5, "Luxor returned an invalid SSH certificate authority")
	}
	discovery := connect.NewClient[tenkiproto.ListActiveSSHGatewaysRequest, tenkiproto.ListActiveSSHGatewaysResponse](client, base+"ListActiveSSHGateways", connect.WithGRPC(), connect.WithReadMaxBytes(1<<20))
	query := connect.NewRequest(&tenkiproto.ListActiveSSHGatewaysRequest{SessionId: output.SessionID})
	query.Header().Set("Authorization", "Bearer "+credential.key)
	listed, err := discovery.CallUnary(ctx, query)
	if err != nil {
		return "", "", tenkiAuthorityRequestError(ctx, "gateway identity", err)
	}
	alias, identities, err := tenkiGatewayAuthority(gateway, output.SessionID, listed.Msg.GetGateways())
	if err != nil {
		return "", "", err
	}
	trustFile, err := writeTenkiSSHAuthority(output, identities, ca)
	return trustFile, alias, err
}

func tenkiAuthorityRequestError(ctx context.Context, operation string, err error) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	// Remote error messages may echo credentials; retain the actionable status
	// without rendering arbitrary server-provided details.
	return shared.ExitErrorWithCause(5, fmt.Sprintf("Luxor SSH %s request failed (%s)", operation, connect.CodeOf(err)), err)
}

func writeTenkiSSHAuthority(output tenkiSSHCommandOutput, identities []string, ca ssh.PublicKey) (string, error) {
	if strings.ContainsAny(output.SessionID, "\r\n\x00") {
		return "", core.Exit(5, "Luxor session identity contains a control character")
	}
	session := core.NormalizeLeaseSlug(output.SessionID)
	if session == "" {
		return "", core.Exit(5, "Luxor session identity is empty")
	}
	dir := filepath.Dir(output.CertificateFile)
	name := filepath.Join(dir, "crabbox_known_hosts_"+session)
	marker := "# Crabbox Tenki SSH authority for " + output.SessionID + "\n"
	if info, err := os.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return "", core.Exit(5, "Luxor SSH authority destination is not a regular file")
		}
		previous, err := os.Open(name)
		if err != nil {
			return "", core.Exit(5, "cannot read Luxor SSH authority destination")
		}
		prefix, readErr := io.ReadAll(io.LimitReader(previous, int64(len(marker))))
		closeErr := previous.Close()
		if readErr != nil || closeErr != nil || string(prefix) != marker {
			return "", core.Exit(5, "refusing to replace an unowned Luxor SSH authority file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", core.Exit(5, "cannot inspect Luxor SSH authority destination")
	}
	file, err := os.CreateTemp(dir, ".crabbox-tenki-authority-*")
	if err != nil {
		return "", fmt.Errorf("create Luxor SSH authority file: %w", err)
	}
	defer os.Remove(file.Name())
	data := marker + "@cert-authority " + strings.Join(identities, ",") + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ca))) + "\n"
	_, writeErr := io.WriteString(file, data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return "", fmt.Errorf("write Luxor SSH authority file: %w", err)
	}
	if err := os.Rename(file.Name(), name); err != nil {
		return "", fmt.Errorf("replace Luxor SSH authority file: %w", err)
	}
	return name, nil
}
