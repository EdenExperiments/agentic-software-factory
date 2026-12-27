package sweeps_test

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/factory/sweeps"
)

func TestCommitSigner_OffMode(t *testing.T) {
	for _, mode := range []sweeps.SigningMode{"", sweeps.SigningModeOff, "OFF"} {
		signer, err := sweeps.NewCommitSigner(sweeps.SigningConfig{Mode: mode})
		if err != nil {
			t.Fatalf("mode %q: unexpected error: %v", mode, err)
		}
		if signer.Enabled() {
			t.Fatalf("mode %q: expected disabled", mode)
		}
		if signer.Mode() != sweeps.SigningModeOff {
			t.Fatalf("mode %q: got %q, want off", mode, signer.Mode())
		}
		if args := signer.GitConfigArgs(); len(args) != 0 {
			t.Fatalf("mode %q: expected empty config args, got %v", mode, args)
		}
		if flags := signer.CommitFlags(); len(flags) != 1 || flags[0] != "--no-gpg-sign" {
			t.Fatalf("mode %q: expected [--no-gpg-sign], got %v", mode, flags)
		}
		if env := signer.GitEnv(); len(env) != 0 {
			t.Fatalf("mode %q: expected empty env, got %v", mode, env)
		}
		if err := signer.Validate(); err != nil {
			t.Fatalf("mode %q: unexpected validate error: %v", mode, err)
		}
		if got := signer.String(); got != "signing(mode=off)" {
			t.Fatalf("mode %q: got summary %q", mode, got)
		}
	}
}

func TestCommitSigner_InvalidModesAndEnv(t *testing.T) {
	_, err := sweeps.NewCommitSigner(sweeps.SigningConfig{Mode: "x509"})
	if !errors.Is(err, sweeps.ErrInvalidSigningConfig) {
		t.Fatalf("expected ErrInvalidSigningConfig for unknown mode, got %v", err)
	}

	_, err = sweeps.NewCommitSigner(sweeps.SigningConfig{
		Mode:          sweeps.SigningModeOff,
		PassphraseEnv: "BAD-ENV-NAME;rm",
	})
	if !errors.Is(err, sweeps.ErrInvalidSigningConfig) {
		t.Fatalf("expected ErrInvalidSigningConfig for bad passphrase_env, got %v", err)
	}
}

func TestCommitSigner_SSH(t *testing.T) {
	dir := t.TempDir()
	pemHeader := "-----BEGIN " + "OPENSSH PRIVATE KEY-----"
	pemFooter := "-----END " + "OPENSSH PRIVATE KEY-----"
	privKeyContent := strings.Join([]string{pemHeader, "super-secret-key-material-xyz", pemFooter, ""}, "\n")
	privKeyPath := dir + "/id_ed25519"
	writeFile(t, privKeyPath, []byte(privKeyContent), 0o600)

	pubKeyPath := dir + "/id_ed25519.pub"
	writeFile(t, pubKeyPath, []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey factory@host\n"), 0o644)

	badPermKey := dir + "/id_open"
	writeFile(t, badPermKey, []byte(privKeyContent), 0o644)

	badFormatKey := dir + "/id_bad"
	writeFile(t, badFormatKey, []byte("not-a-valid-ssh-key-secret-value\n"), 0o600)

	badPubKey := dir + "/id_bad.pub"
	writeFile(t, badPubKey, []byte("totally-not-a-pubkey\n"), 0o644)

	allowedSigners := dir + "/allowed_signers"
	writeFile(t, allowedSigners, []byte("factory@host ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey\n"), 0o644)

	symlinkKey := dir + "/id_symlink"
	makeSymlink(t, privKeyPath, symlinkKey)

	t.Setenv("FACTORY_SIGN_PASS", "ultra-secret-passphrase-999")

	t.Run("valid private key 0600", func(t *testing.T) {
		signer, err := sweeps.NewCommitSigner(sweeps.SigningConfig{
			Mode:               sweeps.SigningModeSSH,
			KeyPath:            privKeyPath,
			SSHKeygenProgram:   "ssh-keygen",
			AllowedSignersFile: allowedSigners,
			PassphraseEnv:      "FACTORY_SIGN_PASS",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !signer.Enabled() || signer.Mode() != sweeps.SigningModeSSH {
			t.Fatalf("expected enabled ssh signer")
		}
		args := strings.Join(signer.GitConfigArgs(), " ")
		if !strings.Contains(args, "commit.gpgsign=true") ||
			!strings.Contains(args, "gpg.format=ssh") ||
			!strings.Contains(args, "user.signingkey="+privKeyPath) ||
			!strings.Contains(args, "gpg.ssh.program=ssh-keygen") ||
			!strings.Contains(args, "gpg.ssh.allowedSignersFile="+allowedSigners) {
			t.Fatalf("unexpected git config args: %s", args)
		}
		assertNoSecretLeak(t, args, signer.GitEnv(), signer.String())
		if flags := signer.CommitFlags(); len(flags) != 1 || flags[0] != "-S" {
			t.Fatalf("expected [-S], got %v", flags)
		}
	})

	t.Run("valid public key for ssh-agent", func(t *testing.T) {
		signer, err := sweeps.NewCommitSigner(sweeps.SigningConfig{
			Mode:    sweeps.SigningModeSSH,
			KeyPath: pubKeyPath,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !signer.Enabled() {
			t.Fatalf("expected enabled signer")
		}
	})

	cases := []struct {
		name string
		cfg  sweeps.SigningConfig
	}{
		{name: "empty path", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeSSH}},
		{name: "relative path", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeSSH, KeyPath: "id_ed25519"}},
		{name: "missing file", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeSSH, KeyPath: dir + "/missing"}},
		{name: "directory path", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeSSH, KeyPath: dir}},
		{name: "symlink rejected", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeSSH, KeyPath: symlinkKey}},
		{name: "world readable private key", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeSSH, KeyPath: badPermKey}},
		{name: "malformed private key", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeSSH, KeyPath: badFormatKey}},
		{name: "malformed public key", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeSSH, KeyPath: badPubKey}},
		{name: "flag injection in program", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeSSH, KeyPath: privKeyPath, SSHKeygenProgram: "--exec=sh"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sweeps.NewCommitSigner(tc.cfg)
			if !errors.Is(err, sweeps.ErrInvalidSigningConfig) {
				t.Fatalf("expected ErrInvalidSigningConfig, got %v", err)
			}
			if strings.Contains(err.Error(), "super-secret-key-material") || strings.Contains(err.Error(), "not-a-valid-ssh-key-secret-value") {
				t.Fatalf("error leaked key material: %v", err)
			}
		})
	}
}

func TestCommitSigner_GPG(t *testing.T) {
	dir := t.TempDir()
	gpgHome := dir + "/gnupg"
	makeDir(t, gpgHome, 0o700)

	openGPGHome := dir + "/gnupg-open"
	makeDir(t, openGPGHome, 0o755)

	t.Setenv("FACTORY_GPG_PASS", "ultra-secret-passphrase-999")

	t.Run("valid gpg key and homedir", func(t *testing.T) {
		signer, err := sweeps.NewCommitSigner(sweeps.SigningConfig{
			Mode:          sweeps.SigningModeGPG,
			GPGKeyID:      "0123456789ABCDEF0123456789ABCDEF01234567",
			KeyPath:       gpgHome,
			GPGProgram:    "gpg",
			PassphraseEnv: "FACTORY_GPG_PASS",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		args := strings.Join(signer.GitConfigArgs(), " ")
		if !strings.Contains(args, "commit.gpgsign=true") ||
			!strings.Contains(args, "gpg.format=openpgp") ||
			!strings.Contains(args, "user.signingkey=0123456789ABCDEF0123456789ABCDEF01234567") ||
			!strings.Contains(args, "gpg.program=gpg") {
			t.Fatalf("unexpected gpg config args: %s", args)
		}
		env := signer.GitEnv()
		if len(env) != 1 || env[0] != "GNUPGHOME="+gpgHome {
			t.Fatalf("unexpected gpg env: %v", env)
		}
		assertNoSecretLeak(t, args, env, signer.String())
	})

	cases := []struct {
		name string
		cfg  sweeps.SigningConfig
	}{
		{name: "empty key id", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeGPG}},
		{name: "short key id", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeGPG, GPGKeyID: "ABCD"}},
		{name: "flag injection key id", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeGPG, GPGKeyID: "--output=/tmp/x"}},
		{name: "non-hex key id", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeGPG, GPGKeyID: "ZZZZZZZZ"}},
		{name: "open homedir perms", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeGPG, GPGKeyID: "0123456789ABCDEF", KeyPath: openGPGHome}},
		{name: "missing homedir", cfg: sweeps.SigningConfig{Mode: sweeps.SigningModeGPG, GPGKeyID: "0123456789ABCDEF", KeyPath: dir + "/nope"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sweeps.NewCommitSigner(tc.cfg)
			if !errors.Is(err, sweeps.ErrInvalidSigningConfig) {
				t.Fatalf("expected ErrInvalidSigningConfig, got %v", err)
			}
		})
	}
}

func assertNoSecretLeak(t *testing.T, args string, env []string, summary string) {
	t.Helper()
	forbidden := []string{"super-secret-key-material", "ultra-secret-passphrase-999"}
	haystack := args + "\n" + strings.Join(env, "\n") + "\n" + summary
	for _, secret := range forbidden {
		if strings.Contains(haystack, secret) {
			t.Fatalf("secret %q leaked into signer output: %s", secret, haystack)
		}
	}
}

func writeFile(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func makeDir(t *testing.T, path string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(path, perm); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func makeSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, target, err)
	}
}
