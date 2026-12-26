package tenki

import core "github.com/openclaw/crabbox/internal/cli"

func (Provider) ConfigShowSection(cfg core.Config) core.ProviderConfigShowSection {
	cli, endpoint := tenkiCLIPath(cfg), core.ConfigShowURL(cfg.Tenki.Endpoint)
	return core.ProviderConfigShowSection{
		JSONKey: tenkiProvider, TextLabel: tenkiProvider, Providers: []string{tenkiProvider},
		Fields: []core.ProviderConfigShowField{
			{JSONName: "cliPath", JSONValue: cli, TextName: "cli", TextValue: cli},
			{JSONName: "endpoint", JSONValue: endpoint, TextName: "endpoint", TextValue: core.Blank(endpoint, "-")},
		},
	}
}
