package reviewservice

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/codeintel"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/agentspecs"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
)

// TreeReaderSnapshotAdapter adapts internal/codeintel.TreeReader (e.g. os.OpenRoot)
// into reviewengine.FileSnapshotReader for $0 grounding verification.
type TreeReaderSnapshotAdapter struct {
	Head codeintel.TreeReader
	Base codeintel.TreeReader
}

// ReadFile reads filePath from Head (when ref is empty or "HEAD") or Base (for base refs).
func (a *TreeReaderSnapshotAdapter) ReadFile(ctx context.Context, ref, filePath string) ([]byte, error) {
	if a == nil {
		return nil, errors.New("reviewservice: tree snapshot adapter is nil")
	}
	clean := normalizeRelPath(filePath)
	if clean == "" {
		return nil, fmt.Errorf("reviewservice: invalid repository path %q", filePath)
	}
	reader := a.Head
	if !isHeadRef(ref) && a.Base != nil {
		reader = a.Base
	}
	if reader == nil {
		return nil, fmt.Errorf("reviewservice: no tree reader configured for ref %q", ref)
	}
	return reader.ReadFile(ctx, clean)
}

// ForgeSnapshotReader implements reviewengine.FileSnapshotReader via forge.GitForgePort.GetFileContent,
// mapping ref "HEAD" to HeadSHA and rejecting traversal/absolute paths.
type ForgeSnapshotReader struct {
	Forge   forge.GitForgePort
	Repo    forge.RepoID
	HeadSHA string
	BaseSHA string
}

// ReadFile reads filePath at ref (resolving "HEAD" to HeadSHA and "base_sha" to BaseSHA).
func (r *ForgeSnapshotReader) ReadFile(ctx context.Context, ref, filePath string) ([]byte, error) {
	if r == nil || r.Forge == nil {
		return nil, errors.New("reviewservice: forge snapshot reader is nil")
	}
	clean := normalizeRelPath(filePath)
	if clean == "" {
		return nil, fmt.Errorf("reviewservice: invalid repository path %q", filePath)
	}
	targetRef := r.resolveRef(ref)
	return r.Forge.GetFileContent(ctx, r.Repo, clean, targetRef)
}

func (r *ForgeSnapshotReader) resolveRef(ref string) string {
	trimmed := strings.TrimSpace(ref)
	if isHeadRef(trimmed) {
		return r.HeadSHA
	}
	if strings.EqualFold(trimmed, "base_sha") && r.BaseSHA != "" {
		return r.BaseSHA
	}
	return trimmed
}

func isHeadRef(ref string) bool {
	trimmed := strings.TrimSpace(ref)
	return trimmed == "" || strings.EqualFold(trimmed, reviewengine.RefHEAD)
}

// PromptContext holds RepoMap intelligence extracted via internal/codeintel plus
// rendered static-prefix context metadata from pkg/agentspecs.
type PromptContext struct {
	RepoMap    agentspecs.RepoMap
	AgentsMD   string
	Summary    string
	PromptHash string
}

// BuildPromptContext extracts pure-AST RepoMap context using internal/codeintel
// and renders cache-stable metadata via pkg/agentspecs.BuildReviewerPrompt.
func BuildPromptContext(
	ctx context.Context,
	tree codeintel.TreeReader,
	baseSHA string,
	owningPaths []string,
) (PromptContext, error) {
	if tree == nil {
		return PromptContext{}, errors.New("reviewservice: codeintel tree reader is required")
	}
	repoMap, err := codeintel.ExtractRepoMap(ctx, codeintel.ExtractRequest{
		Tree:        tree,
		BaseSHA:     baseSHA,
		OwningPaths: owningPaths,
	})
	if err != nil {
		return PromptContext{}, fmt.Errorf("extract repo map: %w", err)
	}
	rendered, err := agentspecs.BuildReviewerPrompt(agentspecs.ReviewerPromptRequest{
		Lens:    agentspecs.ReviewLensCorrectness,
		Mode:    agentspecs.ReviewModePROnly,
		RepoMap: repoMap,
	})
	if err != nil {
		return PromptContext{}, fmt.Errorf("build reviewer prompt context: %w", err)
	}
	return PromptContext{
		RepoMap:    repoMap,
		AgentsMD:   repoMap.AgentsMD,
		Summary:    rendered.StaticPrefix,
		PromptHash: rendered.PromptHash,
	}, nil
}

// MapSnapshotReader implements reviewengine.FileSnapshotReader over an in-memory
// map of repo-relative file paths to contents (used as Path B fallback when
// callers pass TouchedFileContents without a custom Engine).
type MapSnapshotReader struct {
	files map[string][]byte
}

// NewMapSnapshotReader constructs a MapSnapshotReader with normalized repo-relative keys.
func NewMapSnapshotReader(contents map[string]string) *MapSnapshotReader {
	files := make(map[string][]byte, len(contents))
	for rawPath, body := range contents {
		if clean := normalizeRelPath(rawPath); clean != "" {
			files[clean] = []byte(body)
		}
	}
	return &MapSnapshotReader{files: files}
}

// ReadFile returns the file contents for filePath or an error if absent.
func (m *MapSnapshotReader) ReadFile(ctx context.Context, _, filePath string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("reviewservice: map snapshot reader is nil")
	}
	clean := normalizeRelPath(filePath)
	if clean == "" {
		return nil, fmt.Errorf("reviewservice: invalid repository path %q", filePath)
	}
	data, ok := m.files[clean]
	if !ok {
		return nil, fmt.Errorf("reviewservice: file %q not found in snapshot", clean)
	}
	out := make([]byte, len(data))
	copy(out, data)
	return out, nil
}

// Compile-time interface checks.
var (
	_ reviewengine.FileSnapshotReader = (*TreeReaderSnapshotAdapter)(nil)
	_ reviewengine.FileSnapshotReader = (*ForgeSnapshotReader)(nil)
	_ reviewengine.FileSnapshotReader = (*MapSnapshotReader)(nil)
)
