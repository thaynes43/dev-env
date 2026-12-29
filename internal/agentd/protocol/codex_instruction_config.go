package protocol

import (
	"errors"
	"io"
	"os"
	"syscall"

	"github.com/pelletier/go-toml/v2"
)

type codexInstructionInputs struct {
	Developer   string   `toml:"developer_instructions"`
	Fallbacks   []string `toml:"project_doc_fallback_filenames"`
	DocMaxBytes *int     `toml:"project_doc_max_bytes"`
}

type codexInstructionConfig struct {
	codexInstructionInputs
	Profile  string                            `toml:"profile"`
	Profiles map[string]codexInstructionInputs `toml:"profiles"`
}

func ReadCodexInstructionConfig(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 256<<10 {
		return nil, errors.New("native Codex configuration type or size is unconfirmed")
	}
	return io.ReadAll(io.LimitReader(f, (256<<10)+1))
}

func decodeCodexInstructionConfig(data []byte) (codexInstructionConfig, error) {
	var cfg codexInstructionConfig
	if len(data) > 256<<10 || toml.Unmarshal(data, &cfg) != nil {
		return cfg, errors.New("native Codex configuration is invalid or exceeds its bound")
	}
	if _, ok := cfg.Profiles[cfg.Profile]; cfg.Profile != "" && !ok {
		return cfg, errors.New("native Codex configuration names an unknown profile")
	}
	return cfg, nil
}

// CodexPublishingFallbacks reads the same mounted Codex source used to
// render agentd's configuration. Protect every configured profile.
func CodexPublishingFallbacks(path string) ([]string, error) {
	data, err := ReadCodexInstructionConfig(path)
	if err != nil {
		return nil, errors.New("the mounted agentd Codex configuration is unreadable")
	}
	cfg, err := decodeCodexInstructionConfig(data)
	if err != nil {
		return nil, err
	}
	fallbacks := CodexProjectFallbacks(cfg.Fallbacks)
	for _, p := range cfg.Profiles {
		fallbacks = append(fallbacks, p.Fallbacks...)
	}
	return fallbacks, nil
}

func DecodeCodexInstructionInputs(data []byte) (string, []string, int, error) {
	cfg, err := decodeCodexInstructionConfig(data)
	if err != nil {
		return "", nil, 0, err
	}
	if cfg.Profile != "" {
		p := cfg.Profiles[cfg.Profile]
		if p.Developer != "" {
			cfg.Developer = p.Developer
		}
		if p.DocMaxBytes != nil {
			cfg.DocMaxBytes = p.DocMaxBytes
		}
		if p.Fallbacks != nil {
			cfg.Fallbacks = p.Fallbacks
		}
	}
	docMax := 0
	if cfg.DocMaxBytes != nil {
		docMax = *cfg.DocMaxBytes
	}
	return cfg.Developer, cfg.Fallbacks, docMax, nil
}
