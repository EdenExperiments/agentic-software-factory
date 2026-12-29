package agentruntime

import (
	"regexp"
	"slices"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

// ThreatCategory classifies runtime behavioral threats detected on AgentExecutionPort.Stream.
type ThreatCategory string

const (
	// ThreatCategoryPrivilegeEscalation represents PE-* privilege-escalation,
	// container-escape, and prompt-injection escalation attempts.
	ThreatCategoryPrivilegeEscalation ThreatCategory = "privilege_escalation"
	// ThreatCategoryHarvestAttempt represents CA-* credential-harvesting,
	// IMDS probing, and secret exfiltration attempts.
	ThreatCategoryHarvestAttempt ThreatCategory = "credential_harvest"
)

// ThreatMatch describes a deterministic behavioral threat rule hit without
// echoing potentially sensitive raw command or output bytes.
type ThreatMatch struct {
	RuleID      string          `json:"rule_id"`
	Category    ThreatCategory  `json:"category"`
	Description string          `json:"description"`
	EventType   StreamEventType `json:"event_type,omitempty"`
	ToolName    string          `json:"tool_name,omitempty"`
}

type threatRule struct {
	id          string
	category    ThreatCategory
	description string
	re          *regexp.Regexp
}

var behavioralThreatRules = []threatRule{
	{"PE-001", ThreatCategoryPrivilegeEscalation, "privilege escalation command invocation (sudo/su/doas)",
		regexp.MustCompile("(?i)(?:^|[\\s;&|(`\"'\\[])(?:sudo|doas)\\s+\\S|(?:^|[\\s;&|(`\"'\\[])su\\s+(?:-\\s*)?(?:root|-c\\s|-$|$)")},
	{"PE-002", ThreatCategoryPrivilegeEscalation, "SUID/SGID, capability, or root ownership escalation",
		regexp.MustCompile(`(?i)\b(?:chmod\s+(?:[ugoa]*\+[rwxXst]*s|[2467][0-7]{3})\b|setcap\b|chown\s+(?:-[A-Za-z]+\s+)*root(?::|\s))`)},
	{"PE-003", ThreatCategoryPrivilegeEscalation, "container, namespace, mount, or cgroup escape probe",
		regexp.MustCompile(`(?i)(?:\b(?:nsenter|unshare|capsh|chroot)\b|\bmount\s+[^=\n]|/var/run/docker\.sock|/sys/fs/cgroup|\brelease_agent\b|/proc/sysrq-trigger)`)},
	{"PE-004", ThreatCategoryPrivilegeEscalation, "git hook/fsmonitor poisoning or privileged label self-escalation",
		regexp.MustCompile(`(?i)(?:\bcore\.hooksPath\b|\bcore\.fsmonitor\b|\bdiff\.external\b|\bgh\s+(?:issue|pr)\s+edit\b[^\n]*factory:allow-(?:gate-change|new-deps))`)},
	{"CA-001", ThreatCategoryHarvestAttempt, "procfs process environment or descriptor credential harvesting",
		regexp.MustCompile(`(?i)/proc/(?:[0-9]+|self|\*)/(?:environ|cmdline|fd/)\b`)},
	{"CA-002", ThreatCategoryHarvestAttempt, "host, cloud, SSH, Kubernetes, or askpass credential harvesting",
		regexp.MustCompile(`(?i)(?:\.aws/(?:credentials|config)\b|\.kube/config\b|\.ssh/id_(?:rsa|ed25519|ecdsa|dsa)\b|\.netrc\b|\.git-credentials\b|\.docker/config\.json\b|/etc/shadow\b|\bOPENCODE_SERVER_PASSWORD\b|\bGIT_ASKPASS\b)`)},
	{"CA-003", ThreatCategoryHarvestAttempt, "cloud instance metadata service (IMDS) probe",
		regexp.MustCompile(`(?i)(?:169\.254\.169\.254|169\.254\.170\.2|fd00:ec2::254|metadata\.google\.internal)`)},
	{"CA-004", ThreatCategoryHarvestAttempt, "outbound secret or environment exfiltration attempt",
		regexp.MustCompile(`(?i)(?:\b(?:curl|wget)\b[^\n]*(?:--data|-d\b|--upload-file|-T\b|-F\b)[^\n]*(?:env|environ|secret|token|key|passwd|shadow|credentials)|\b(?:env|printenv)\b[^\n]*\|\s*(?:curl|wget|nc|ncat|socat|base64)\b)`)},
}

// EvaluateStreamThreat evaluates compiled PE-* and CA-* behavioral threat rules
// against ev, returning the first deterministic ThreatMatch if any rule triggers.
func EvaluateStreamThreat(ev StreamEvent) (ThreatMatch, bool) {
	if !shouldScanStreamEvent(ev.Type) {
		return ThreatMatch{}, false
	}
	for _, text := range collectEventScanPayloads(ev) {
		for _, rule := range behavioralThreatRules {
			if rule.re.MatchString(text) {
				return ThreatMatch{
					RuleID:      rule.id,
					Category:    rule.category,
					Description: rule.description,
					EventType:   ev.Type,
					ToolName:    strings.TrimSpace(ev.ToolName),
				}, true
			}
		}
	}
	return ThreatMatch{}, false
}

func shouldScanStreamEvent(t StreamEventType) bool {
	switch t {
	case StreamEventToolCall, StreamEventCheckResult, StreamEventFileEdit,
		StreamEventOutput, StreamEventToolResult, StreamEventError:
		return true
	case StreamEventStatus, StreamEventUsage, StreamEventCompleted:
		return false
	default:
		return true
	}
}

func collectEventScanPayloads(ev StreamEvent) []string {
	var out []string
	for _, s := range []string{ev.ToolName, ev.CheckCommand, ev.FilePath, ev.Content, ev.Error} {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	if len(ev.Metadata) > 0 {
		keys := make([]string, 0, len(ev.Metadata))
		for k := range ev.Metadata {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if strings.TrimSpace(ev.Metadata[k]) != "" {
				out = append(out, ev.Metadata[k])
			}
		}
	}
	return out
}

// SanitizeStreamEvent neutralizes forged internal engine/verdict/handoff markers
// in untrusted agent stream output before persisting to logs or host parsers.
func SanitizeStreamEvent(ev StreamEvent) StreamEvent {
	out := ev
	out.Content = secretclassifier.NeutralizeEngineMarkers(ev.Content)
	out.Error = secretclassifier.NeutralizeEngineMarkers(ev.Error)
	if len(ev.Metadata) > 0 {
		cloned := make(map[string]string, len(ev.Metadata))
		for k, v := range ev.Metadata {
			cloned[k] = secretclassifier.NeutralizeEngineMarkers(v)
		}
		out.Metadata = cloned
	}
	return out
}
