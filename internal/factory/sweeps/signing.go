package sweeps

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// SigningMode configures optional host-side git commit signing.
type SigningMode string

const (
	// SigningModeOff disables host commit signing (default).
	SigningModeOff SigningMode = "off"
	// SigningModeSSH signs host-prepared commits with an SSH signing key.
	SigningModeSSH SigningMode = "ssh"
	// SigningModeGPG signs host-prepared commits with an OpenPGP/GPG key.
	SigningModeGPG SigningMode = "gpg"
)

var (
	// ErrInvalidSigningConfig indicates host commit signing is misconfigured.
	ErrInvalidSigningConfig = errors.New("invalid commit signing configuration")

	gpgKeyIDRegexp    = regexp.MustCompile(`^[0-9A-Fa-f]{8,40}$`)
	envVarNameRegexp  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	execNameRegexp    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	sshPublicPrefixes = []string{
		"ssh-ed25519 ",
		"ssh-rsa ",
		"ecdsa-sha2-nistp256 ",
		"ecdsa-sha2-nistp384 ",
		"ecdsa-sha2-nistp521 ",
		"sk-ssh-ed25519@openssh.com ",
		"sk-ecdsa-sha2-nistp256@openssh.com ",
	}
	sshPrivateHeaders = []string{
		"-----BEGIN OPENSSH PRIVATE KEY-----",
		"-----BEGIN RSA PRIVATE KEY-----",
		"-----BEGIN EC PRIVATE KEY-----",
		"-----BEGIN PRIVATE KEY-----",
		"-----BEGIN ENCRYPTED PRIVATE KEY-----",
	}
)

const maxSigningKeyReadBytes = 16 * 1024

// SigningConfig defines optional host SSH/GPG commit signing settings.
// Key material and passphrases are never accepted directly as strings.
type SigningConfig struct {
	Mode               SigningMode
	KeyPath            string
	GPGKeyID           string
	GPGProgram         string
	SSHKeygenProgram   string
	AllowedSignersFile string
	PassphraseEnv      string
}

// CommitSigner builds safe, secret-free git config arguments and flags for
// optional host-side SSH or GPG commit signing.
type CommitSigner struct {
	mode               SigningMode
	keyPath            string
	gpgKeyID           string
	gpgProgram         string
	sshKeygenProgram   string
	allowedSignersFile string
	passphraseEnv      string
}

// NewCommitSigner validates cfg and returns a CommitSigner.
// It fails closed when signing is enabled with an invalid mode, missing or
// insecure key path, malformed key format, or unsafe program/env names.
func NewCommitSigner(cfg SigningConfig) (*CommitSigner, error) {
	mode := SigningMode(strings.ToLower(strings.TrimSpace(string(cfg.Mode))))
	if mode == "" {
		mode = SigningModeOff
	}
	if err := validateOptionalEnvName(cfg.PassphraseEnv); err != nil {
		return nil, err
	}

	switch mode {
	case SigningModeOff:
		return &CommitSigner{mode: SigningModeOff}, nil
	case SigningModeSSH:
		return newSSHCommitSigner(cfg)
	case SigningModeGPG:
		return newGPGCommitSigner(cfg)
	default:
		return nil, fmt.Errorf("%w: unsupported signing mode %q (expected off, ssh, or gpg)", ErrInvalidSigningConfig, cfg.Mode)
	}
}

func newSSHCommitSigner(cfg SigningConfig) (*CommitSigner, error) {
	keyPath, err := cleanAndValidateKeyPath(cfg.KeyPath, "ssh key path")
	if err != nil {
		return nil, err
	}
	if err := validateSSHKeyFile(keyPath); err != nil {
		return nil, err
	}
	sshKeygen, err := validateOptionalProgram(cfg.SSHKeygenProgram, "ssh_keygen_program")
	if err != nil {
		return nil, err
	}
	allowedSigners := ""
	if strings.TrimSpace(cfg.AllowedSignersFile) != "" {
		allowedSigners, err = cleanAndValidateRegularFile(cfg.AllowedSignersFile, "allowed_signers_file")
		if err != nil {
			return nil, err
		}
	}
	return &CommitSigner{
		mode:               SigningModeSSH,
		keyPath:            keyPath,
		sshKeygenProgram:   sshKeygen,
		allowedSignersFile: allowedSigners,
		passphraseEnv:      strings.TrimSpace(cfg.PassphraseEnv),
	}, nil
}

func newGPGCommitSigner(cfg SigningConfig) (*CommitSigner, error) {
	keyID := strings.TrimSpace(cfg.GPGKeyID)
	if !gpgKeyIDRegexp.MatchString(keyID) {
		return nil, fmt.Errorf("%w: gpg_key_id must be 8-40 hexadecimal characters", ErrInvalidSigningConfig)
	}
	gpgProgram, err := validateOptionalProgram(cfg.GPGProgram, "gpg_program")
	if err != nil {
		return nil, err
	}
	keyPath := ""
	if strings.TrimSpace(cfg.KeyPath) != "" {
		keyPath, err = validateGPGHomePath(cfg.KeyPath)
		if err != nil {
			return nil, err
		}
	}
	return &CommitSigner{
		mode:          SigningModeGPG,
		keyPath:       keyPath,
		gpgKeyID:      keyID,
		gpgProgram:    gpgProgram,
		passphraseEnv: strings.TrimSpace(cfg.PassphraseEnv),
	}, nil
}

// Mode returns the active SigningMode.
func (s *CommitSigner) Mode() SigningMode {
	if s == nil || s.mode == "" {
		return SigningModeOff
	}
	return s.mode
}

// Enabled reports whether commit signing is active (ssh or gpg).
func (s *CommitSigner) Enabled() bool {
	m := s.Mode()
	return m == SigningModeSSH || m == SigningModeGPG
}

// Validate re-checks the signer's key path and invariants fail-closed.
func (s *CommitSigner) Validate() error {
	if s == nil || s.Mode() == SigningModeOff {
		return nil
	}
	switch s.mode {
	case SigningModeOff:
		return nil
	case SigningModeSSH:
		return validateSSHKeyFile(s.keyPath)
	case SigningModeGPG:
		if !gpgKeyIDRegexp.MatchString(s.gpgKeyID) {
			return fmt.Errorf("%w: invalid gpg_key_id", ErrInvalidSigningConfig)
		}
		if s.keyPath != "" {
			_, err := validateGPGHomePath(s.keyPath)
			return err
		}
		return nil
	default:
		return fmt.Errorf("%w: unsupported signing mode %q", ErrInvalidSigningConfig, s.mode)
	}
}

// GitConfigArgs returns safe git -c key=value arguments for commit signing.
// It never embeds key contents or passphrase values.
func (s *CommitSigner) GitConfigArgs() []string {
	if !s.Enabled() {
		return nil
	}
	switch s.mode {
	case SigningModeOff:
		return nil
	case SigningModeSSH:
		args := []string{
			"-c", "commit.gpgsign=true",
			"-c", "gpg.format=ssh",
			"-c", "user.signingkey=" + s.keyPath,
		}
		if s.sshKeygenProgram != "" {
			args = append(args, "-c", "gpg.ssh.program="+s.sshKeygenProgram)
		}
		if s.allowedSignersFile != "" {
			args = append(args, "-c", "gpg.ssh.allowedSignersFile="+s.allowedSignersFile)
		}
		return args
	case SigningModeGPG:
		args := []string{
			"-c", "commit.gpgsign=true",
			"-c", "gpg.format=openpgp",
			"-c", "user.signingkey=" + s.gpgKeyID,
		}
		if s.gpgProgram != "" {
			args = append(args, "-c", "gpg.program="+s.gpgProgram)
		}
		return args
	default:
		return nil
	}
}

// CommitFlags returns git commit/rebase signing flags matching the signer mode.
func (s *CommitSigner) CommitFlags() []string {
	if !s.Enabled() {
		return []string{"--no-gpg-sign"}
	}
	return []string{"-S"}
}

// GitEnv returns safe environment overrides (such as GNUPGHOME) for signing.
// Passphrase values are never copied into the returned slice.
func (s *CommitSigner) GitEnv() []string {
	if s == nil || s.mode != SigningModeGPG || s.keyPath == "" {
		return nil
	}
	return []string{"GNUPGHOME=" + s.keyPath}
}

// String returns a redacted summary safe for structured logs.
func (s *CommitSigner) String() string {
	return s.RedactedSummary()
}

// RedactedSummary returns a log-safe description without key material or passphrases.
func (s *CommitSigner) RedactedSummary() string {
	if s == nil || !s.Enabled() {
		return "signing(mode=off)"
	}
	return fmt.Sprintf("signing(mode=%s)", s.mode)
}

func validateOptionalEnvName(raw string) error {
	name := strings.TrimSpace(raw)
	if name == "" {
		return nil
	}
	if !envVarNameRegexp.MatchString(name) {
		return fmt.Errorf("%w: passphrase_env must be a valid environment variable name", ErrInvalidSigningConfig)
	}
	return nil
}

func validateOptionalProgram(raw, field string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") || strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("%w: invalid %s", ErrInvalidSigningConfig, field)
	}
	if filepath.IsAbs(trimmed) {
		clean := filepath.Clean(trimmed)
		info, err := os.Stat(clean)
		if err != nil {
			return "", fmt.Errorf("%w: %s not accessible", ErrInvalidSigningConfig, field)
		}
		if info.IsDir() || info.Mode().Perm()&0o111 == 0 {
			return "", fmt.Errorf("%w: %s must be an executable file", ErrInvalidSigningConfig, field)
		}
		return clean, nil
	}
	if !execNameRegexp.MatchString(trimmed) {
		return "", fmt.Errorf("%w: %s must be an absolute path or plain executable name", ErrInvalidSigningConfig, field)
	}
	return trimmed, nil
}

func cleanAndValidateKeyPath(raw, field string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s is required", ErrInvalidSigningConfig, field)
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") || strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("%w: invalid %s", ErrInvalidSigningConfig, field)
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("%w: %s must be an absolute path", ErrInvalidSigningConfig, field)
	}
	return clean, nil
}

func cleanAndValidateRegularFile(raw, field string) (string, error) {
	clean, err := cleanAndValidateKeyPath(raw, field)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return "", fmt.Errorf("%w: %s is not accessible", ErrInvalidSigningConfig, field)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %s must be a regular non-symlink file", ErrInvalidSigningConfig, field)
	}
	return clean, nil
}

func validateSSHKeyFile(keyPath string) error {
	info, err := os.Lstat(keyPath)
	if err != nil {
		return fmt.Errorf("%w: ssh key file is not accessible", ErrInvalidSigningConfig)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: ssh key path must be a regular non-symlink file", ErrInvalidSigningConfig)
	}

	isPub := strings.HasSuffix(strings.ToLower(keyPath), ".pub")
	if !isPub && info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: ssh private key permissions %04o are too open (require 0600 or stricter)", ErrInvalidSigningConfig, info.Mode().Perm())
	}

	head, err := readBoundedPrefix(keyPath, maxSigningKeyReadBytes)
	if err != nil {
		return fmt.Errorf("%w: ssh key file could not be read", ErrInvalidSigningConfig)
	}
	if isPub {
		return validateSSHPublicKeyContent(head)
	}
	return validateSSHPrivateKeyContent(head)
}

func validateSSHPublicKeyContent(raw []byte) error {
	trimmed := strings.TrimSpace(string(raw))
	for _, prefix := range sshPublicPrefixes {
		if strings.HasPrefix(trimmed, prefix) {
			return nil
		}
	}
	return fmt.Errorf("%w: ssh public key has unrecognized format", ErrInvalidSigningConfig)
}

func validateSSHPrivateKeyContent(raw []byte) error {
	trimmed := strings.TrimSpace(string(raw))
	for _, header := range sshPrivateHeaders {
		if strings.HasPrefix(trimmed, header) {
			return nil
		}
	}
	return fmt.Errorf("%w: ssh private key has unrecognized format", ErrInvalidSigningConfig)
}

func validateGPGHomePath(raw string) (string, error) {
	clean, err := cleanAndValidateKeyPath(raw, "gpg homedir path")
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return "", fmt.Errorf("%w: gpg homedir is not accessible", ErrInvalidSigningConfig)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("%w: gpg homedir must be a non-symlink directory", ErrInvalidSigningConfig)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%w: gpg homedir permissions %04o are too open (require 0700 or stricter)", ErrInvalidSigningConfig, info.Mode().Perm())
	}
	return clean, nil
}

func readBoundedPrefix(absPath string, limit int64) ([]byte, error) {
	dir := filepath.Dir(absPath)
	base := filepath.Base(absPath)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(base)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, io.LimitReader(f, limit)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
