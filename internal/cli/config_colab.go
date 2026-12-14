package cli

//go:generate go run ../../scripts/configgen -source config_colab.go -output config_colab_generated.go -type ColabConfig -provider colab

type ColabConfig struct {
	GPU string `flag:"colab-gpu" sources:"flag" help:"Google Colab GPU (T4, L4, A100, H100, G4); omit for CPU"`
}
