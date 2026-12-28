package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	maxAliasDepth    = 16
	maxResolvedNodes = 4096
)

func decodeStrictYAMLWithExtensions(data []byte, dst any) (map[string]any, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if err := ensureNoTrailingYAML(dec); err != nil {
		return nil, err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, decodeStrictYAML(data, dst)
	}
	filtered, exts, err := splitTopLevelExtensions(doc.Content[0])
	if err != nil {
		return nil, err
	}
	if len(exts) == 0 {
		return nil, decodeStrictYAML(data, dst)
	}
	budget := maxResolvedNodes
	resolved, err := resolveNodeAliases(filtered, 0, &budget)
	if err != nil {
		return nil, err
	}
	reencoded, err := yaml.Marshal(&yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{resolved}})
	if err != nil {
		return nil, fmt.Errorf("re-encode filtered yaml: %w", err)
	}
	return exts, decodeStrictYAML(reencoded, dst)
}

func splitTopLevelExtensions(root *yaml.Node) (*yaml.Node, map[string]any, error) {
	filtered := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	var exts map[string]any
	for i := 0; i+1 < len(root.Content); i += 2 {
		kNode, vNode := root.Content[i], root.Content[i+1]
		if kNode.Kind != yaml.ScalarNode || !strings.HasPrefix(kNode.Value, "x-") {
			filtered.Content = append(filtered.Content, kNode, vNode)
			continue
		}
		if isBlank(strings.TrimPrefix(kNode.Value, "x-")) {
			return nil, nil, fmt.Errorf("extension key %q must have a non-empty suffix", kNode.Value)
		}
		if exts == nil {
			exts = make(map[string]any)
		}
		if _, dup := exts[kNode.Value]; dup {
			return nil, nil, fmt.Errorf("duplicate top-level extension key %q", kNode.Value)
		}
		var val any
		if err := vNode.Decode(&val); err != nil {
			return nil, nil, fmt.Errorf("decode extension %q: %w", kNode.Value, err)
		}
		exts[kNode.Value] = val
	}
	return filtered, exts, nil
}

func resolveNodeAliases(node *yaml.Node, depth int, budget *int) (*yaml.Node, error) {
	if node == nil {
		return nil, nil
	}
	if budget != nil {
		if *budget--; *budget < 0 {
			return nil, errors.New("yaml alias expansion exceeds maximum node budget")
		}
	}
	if node.Kind == yaml.AliasNode {
		if depth >= maxAliasDepth {
			return nil, errors.New("yaml alias nesting exceeds maximum depth")
		}
		return resolveNodeAliases(node.Alias, depth+1, budget)
	}
	cp := *node
	cp.Anchor, cp.Content = "", make([]*yaml.Node, len(node.Content))
	for i, child := range node.Content {
		var err error
		if cp.Content[i], err = resolveNodeAliases(child, depth, budget); err != nil {
			return nil, err
		}
	}
	return &cp, nil
}

func ensureNoTrailingYAML(dec *yaml.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected trailing YAML document")
		}
		return fmt.Errorf("trailing YAML content: %w", err)
	}
	return nil
}
