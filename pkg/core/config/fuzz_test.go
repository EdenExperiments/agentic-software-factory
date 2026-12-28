package config

import "testing"

func FuzzParseDaemonConfig(f *testing.F) {
	f.Add([]byte(exampleDaemonYAML))
	f.Add([]byte(exampleDaemonYAML + "\nx-meta:\n  env: dev\n"))
	f.Add([]byte("version: 1\n"))
	f.Add([]byte(""))
	f.Add([]byte("unknown: [1, 2, 3]"))

	f.Fuzz(func(t *testing.T, data []byte) {
		cfg, err := ParseDaemonConfig(data)
		if err != nil {
			return
		}
		if cfg.Version != 1 {
			t.Errorf("accepted non-1 version: %d", cfg.Version)
		}
		if len(cfg.Concurrency.Lanes) != len(AllLanes()) {
			t.Errorf("accepted incomplete lane map: %d", len(cfg.Concurrency.Lanes))
		}
	})
}

func FuzzParseRepoConfig(f *testing.F) {
	f.Add([]byte(""))
	f.Add([]byte("version: 1\nbranching:\n  mode: direct\n"))
	f.Add([]byte("x-owner: platform\nversion: 1\nreview:\n  max_rounds: 2\n"))
	f.Add([]byte("version: 1\nissue_contract:\n  mode: lightweight\nexecution:\n  pre_write_triage:\n    enabled: false\n"))
	f.Add([]byte("version: 1\nreview:\n  max_rounds: 99\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		cfg, err := ParseRepoConfig(data)
		if err != nil {
			return
		}
		if cfg.Version != 1 {
			t.Errorf("accepted non-1 version: %d", cfg.Version)
		}
		if cfg.Review.MaxRounds < 0 || cfg.Review.MaxRounds > 5 {
			t.Errorf("accepted out-of-range max_rounds: %d", cfg.Review.MaxRounds)
		}
		if cfg.IssueContract.Mode == "lightweight" && !cfg.Execution.PreWriteTriage.Enabled {
			t.Error("accepted lightweight mode without pre_write_triage")
		}
	})
}
