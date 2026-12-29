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
	maxAliasPaths  = 250_000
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
	if err := index.loadLinks(ctx, g); err != nil {
		return nil, err
	}
	if err := index.checkAliases(g.fallbackNames); err != nil {
		return nil, err
	}
	changes := make([]treeChange, 0, len(files))
	for i, file := range files {
		change, err := index.apply(file)
		if err != nil {
			return nil, fmt.Errorf("publish file %d: %w", i+1, err)
		}
		changes = append(changes, change)
	}
	if err := index.checkAliases(g.fallbackNames); err != nil {
		return nil, err
	}
	return changes, nil
}

func (index treeIndex) loadLinks(ctx context.Context, g github) error {
	for _, entry := range index.entries {
		if entry.Mode != modeLink {
			continue
		}
		if len(index.links) >= maxTreeLinks {
			return errors.New("the base tree has too many symlinks to verify")
		}
		target, err := g.linkTarget(ctx, entry.SHA)
		if err != nil {
			return err
		}
		index.links[entry.Path] = target
	}
	return nil
}

var errAlias = errors.New("a symlink leaves the tree, reaches a protected path, or cannot be resolved")

func (index treeIndex) checkAliases(fallbacks map[string]bool) error {
	if len(index.links) == 0 {
		return nil
	}
	if len(index.links) > maxTreeLinks {
		return errAlias
	}
	children := make(map[string][]string)
	for path := range index.entries {
		children[parent(path)] = append(children[parent(path)], path)
	}
	targets := make(map[string]string, len(index.links))
	for link := range index.links {
		if forbiddenPath(fold(link), fallbacks) {
			return errAlias
		}
		target, err := index.resolveLink(link, fallbacks)
		if err != nil {
			return err
		}
		targets[link] = target
	}
	walk := aliasWalk{index: index, children: children, targets: targets, fallbacks: fallbacks, left: maxAliasPaths}
	for link, target := range targets {
		if err := walk.check(link, target); err != nil {
			return err
		}
	}
	return nil
}

type aliasWalk struct {
	index     treeIndex
	children  map[string][]string
	targets   map[string]string
	fallbacks map[string]bool
	left      int
}

// Traverse the visible directory tree under each symlink. A nested link
// changes the real directory but keeps the spelling that the reader sees.
func (w *aliasWalk) check(visible, actual string) error {
	w.left--
	if w.left < 0 || len(visible) > apiv1.MaxPublishPath ||
		forbiddenPath(fold(visible), w.fallbacks) || forbiddenPath(fold(actual), w.fallbacks) {
		return errAlias
	}
	if w.index.entries[actual].Mode != modeTree {
		return nil
	}
	children := w.children[actual]
	if len(children) == 0 {
		return errAlias
	}
	for _, child := range children {
		name := strings.TrimPrefix(child, actual+"/")
		if forbiddenPath(fold(child), w.fallbacks) {
			return errAlias
		}
		if target, linked := w.targets[child]; linked {
			child = target
		}
		// Each descent extends visible. The path and work limits also
		// refuse directory-link cycles and excessive alias expansion.
		if err := w.check(visible+"/"+name, child); err != nil {
			return err
		}
	}
	return nil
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
	delete(index.links, file.Path)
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
func (index treeIndex) resolveLink(name string, fallbacks map[string]bool) (string, error) {
	prefix := parent(name)
	pending, ok := linkParts(index.links[name])
	if !ok {
		return "", errAlias
	}
	for links, steps := 0, 0; len(pending) > 0; steps++ {
		if links >= 32 || steps >= 512 {
			return "", errAlias
		}
		part := pending[0]
		pending = pending[1:]
		switch part {
		case ".":
			continue
		case "..":
			if prefix == "" {
				return "", errAlias
			}
			prefix = parent(prefix)
			continue
		}
		path := part
		if prefix != "" {
			path = prefix + "/" + part
		}
		entry, exists := index.entries[path]
		if !exists || forbiddenPath(fold(path), fallbacks) {
			return "", errAlias
		}
		if target, isLink := index.links[path]; isLink {
			parts, ok := linkParts(target)
			if !ok {
				return "", errAlias
			}
			pending = append(parts, pending...)
			links++
			continue
		}
		if len(pending) != 0 && entry.Mode != modeTree {
			return "", errAlias
		}
		prefix = path
	}
	if prefix == "" {
		return "", errAlias
	}
	return prefix, nil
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
