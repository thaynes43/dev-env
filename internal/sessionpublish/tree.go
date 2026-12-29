package sessionpublish

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const (
	maxTreeEntries = 25_000
	maxTreeLinks   = 128
)

type treeIndex struct {
	entries map[string]treeEntry
	names   pathNames
	links   map[string]string
}

func indexTree(entries []treeEntry) (treeIndex, error) {
	index := treeIndex{
		entries: make(map[string]treeEntry, len(entries)),
		names:   make(pathNames, len(entries)),
		links:   make(map[string]string),
	}
	for _, entry := range entries {
		if entry.Mode == modeModule {
			return treeIndex{}, errors.New("the base tree contains a submodule")
		}
		if slices.Contains(strings.Split(fold(entry.Path), "/"), ".git") {
			return treeIndex{}, errors.New("the base tree contains a reserved Git path")
		}
		modeOK := entry.Type == "tree" && entry.Mode == modeTree ||
			entry.Type == "blob" && (entry.Mode == modeFile || entry.Mode == modeExec || entry.Mode == modeLink)
		if _, exists := index.entries[entry.Path]; exists || !modeOK || !ValidHead(entry.SHA) ||
			index.names.add(entry.Path, entry.Mode == modeTree) != nil {
			return treeIndex{}, errors.New("the base tree has an unsupported, duplicate or ambiguous entry")
		}
		index.entries[entry.Path] = entry
	}
	// Every directory in a complete recursive Git tree is explicitly present.
	for _, name := range index.names {
		if _, ok := index.entries[name.actual]; !ok {
			return treeIndex{}, errors.New("the base tree is missing a directory entry")
		}
	}
	return index, nil
}

func (g github) workflowTree(ctx context.Context, commit gitCommit) (string, error) {
	entries, err := g.tree(ctx, commit.Tree.SHA, false)
	if err != nil {
		return "", err
	}
	index, err := indexTree(entries)
	if err != nil {
		return "", err
	}
	return index.workflows()
}

func (index treeIndex) workflows() (string, error) {
	name, ok := index.names[".github"]
	if !ok {
		return "", nil
	}
	if name.actual != ".github" || !name.dir {
		return "", errors.New("cannot verify the repository workflow directory")
	}
	return index.entries[name.actual].SHA, nil
}

// plan resolves names on both the base and the proposed tree before any object
// is written. Git paths may not traverse a symlink or replace a directory.
func (index treeIndex) plan(ctx context.Context, g github, files []apiv1.PublishFile) ([]treeChange, error) {
	changes := make([]treeChange, 0, len(files))
	for i, file := range files {
		change, err := index.apply(file)
		if err != nil {
			return nil, fmt.Errorf("publish file %d: %w", i+1, err)
		}
		changes = append(changes, change)
	}

	// A symlink at a protected path would let a change to its ordinary target
	// change protected content. Refuse the entire tree in this case. Resolve
	// every remaining link so an inherited link cannot hide a changed target.
	for _, entry := range index.entries {
		if entry.Mode != modeLink {
			continue
		}
		if forbiddenPath(fold(entry.Path)) {
			return nil, errors.New("cannot verify a symlink at a protected path")
		}
		if _, set := index.links[entry.Path]; !set {
			if len(index.links) >= maxTreeLinks {
				return nil, errors.New("the base tree has too many symlinks to verify")
			}
			target, err := g.linkTarget(ctx, entry.SHA)
			if err != nil {
				return nil, err
			}
			index.links[entry.Path] = target
		}
	}
	for name := range index.links {
		if err := index.resolveLink(name); err != nil {
			return nil, err
		}
	}
	return changes, nil
}

func (index treeIndex) apply(file apiv1.PublishFile) (treeChange, error) {
	change := treeChange{Path: file.Path, Mode: file.Mode, Type: "blob"}
	if existing, ok := index.names[fold(file.Path)]; ok && (existing.actual != file.Path || existing.dir) {
		return treeChange{}, errors.New("path collides with a base entry")
	}
	for prefix := parent(file.Path); prefix != ""; prefix = parent(prefix) {
		if name, exists := index.names[fold(prefix)]; exists && (name.actual != prefix || !name.dir) {
			return treeChange{}, errors.New("a parent path collides with or traverses a base file or symlink")
		}
	}
	if file.Delete {
		base, found := index.entries[file.Path]
		if !found {
			return treeChange{}, errors.New("cannot delete a path absent from the base")
		}
		change.Mode = base.Mode
		delete(index.entries, file.Path)
		return change, nil
	}
	// Keep the original name map as a base-tree fence even for deletions.
	// Validate() already checks all submitted paths against one another.
	for prefix := parent(file.Path); prefix != ""; prefix = parent(prefix) {
		if _, ok := index.entries[prefix]; !ok {
			index.entries[prefix] = treeEntry{Path: prefix, Mode: modeTree, Type: "tree"}
		}
	}
	index.entries[file.Path] = treeEntry{Path: file.Path, Mode: file.Mode, Type: "blob"}
	if file.Mode == modeLink {
		index.links[file.Path] = string(*file.Content)
	}
	return change, nil
}

func parent(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[:i]
	}
	return ""
}

// resolveLink follows one path component at a time. Cleaning a target first
// would incorrectly resolve ".." after a link to a different directory.
func (index treeIndex) resolveLink(name string) error {
	refusal := errors.New("a symlink leaves the tree, reaches a protected path, or cannot be resolved")
	prefix := parent(name)
	pending, ok := linkParts(index.links[name])
	if !ok {
		return refusal
	}
	for links, steps := 0, 0; len(pending) > 0; steps++ {
		if links >= 32 || steps >= 512 {
			return refusal
		}
		part := pending[0]
		pending = pending[1:]
		switch part {
		case ".":
			continue
		case "..":
			if prefix == "" {
				return refusal
			}
			prefix = parent(prefix)
			continue
		}
		path := part
		if prefix != "" {
			path = prefix + "/" + part
		}
		entry, exists := index.entries[path]
		if !exists || forbiddenPath(fold(path)) {
			return refusal
		}
		if target, isLink := index.links[path]; isLink {
			parts, ok := linkParts(target)
			if !ok {
				return refusal
			}
			pending = append(parts, pending...)
			links++
			continue
		}
		if len(pending) != 0 && entry.Mode != modeTree {
			return refusal
		}
		prefix = path
	}
	if prefix == "" {
		return refusal
	}
	if index.entries[prefix].Mode == modeTree {
		inside := prefix + "/"
		hasFile := false
		for path, entry := range index.entries {
			if strings.HasPrefix(path, inside) {
				if forbiddenPath(fold(path)) {
					return refusal
				}
				hasFile = hasFile || entry.Mode != modeTree
			}
		}
		if !hasFile {
			return refusal
		}
	}
	return nil
}

func linkParts(target string) ([]string, bool) {
	if len(target) == 0 || len(target) > apiv1.MaxPublishPath || !utf8.ValidString(target) {
		return nil, false
	}
	parts := strings.Split(target, "/")
	for _, part := range parts {
		if part != "." && part != ".." && !validPath(part) {
			return nil, false
		}
	}
	return parts, true
}
