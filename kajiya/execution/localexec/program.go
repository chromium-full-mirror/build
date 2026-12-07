// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"go.chromium.org/build/kajiya/execution/model"
)

// defaultSearchPath is the PATH of an action that sets none.
var defaultSearchPath = []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"}

// maxSymlinkHops is the most symlinks that one lookup follows, as on Linux.
const maxSymlinkHops = 40

// resolveProgram resolves a bare program name in action.Args[0] against the
// action's PATH (or defaultSearchPath), returning "" if it contains a slash.
func resolveProgram(action *model.Action, root, inputRoot, workDir string) (string, error) {
	name := action.Args[0]
	if strings.Contains(name, "/") {
		return "", nil
	}

	// Take the action's PATH; an explicitly empty PATH searches nothing.
	searchPath := defaultSearchPath
	pathValue := strings.Join(defaultSearchPath, ":")
	for _, v := range action.EnvVars {
		if v.Name == "PATH" {
			pathValue = v.Value
			if v.Value == "" {
				searchPath = nil
			} else {
				searchPath = strings.Split(v.Value, ":")
			}
		}
	}

	// Return the first entry that holds the program.
	view := &sandboxView{root: root, inputRoot: inputRoot, trie: action.InputTrie}
	for _, dir := range searchPath {
		// Join them as execvp does, which keeps relative paths relative.
		program := name
		if dir != "" {
			program = strings.TrimRight(dir, "/") + "/" + name
		}
		abs := program
		if !path.IsAbs(abs) {
			abs = workDir + "/" + abs
		}
		if view.isExecutable(abs) {
			return program, nil
		}
	}
	return "", model.InvalidActionErrorf("program %q not found in PATH %q", name, pathValue)
}

// sandboxView is what an action sees before it starts: root, with the input
// tree at inputRoot and empty systemMountPoints unless inputRoot is "".
type sandboxView struct {
	root      string
	inputRoot string
	trie      *model.DirectoryTrie
}

// sandboxNode is what a sandboxView finds at a path.
type sandboxNode struct {
	exists bool
	dir    bool
	// executable is whether a regular file has an executable bit.
	executable bool
	// symlink is whether the node is a symlink to target.
	symlink bool
	target  string
}

// isExecutable reports whether p, an absolute path, leads to an executable
// regular file. It resolves ".." after symlinks, as the kernel does.
func (v *sandboxView) isExecutable(p string) bool {
	names := strings.Split(p, "/")
	cur := "/"
	hops := 0
	for len(names) > 0 {
		name := names[0]
		names = names[1:]

		// cur holds no symlinks, so ".." is lexical.
		switch name {
		case "", ".":
			continue
		case "..":
			cur = path.Dir(cur)
			continue
		}

		next := path.Join(cur, name)
		n := v.lstat(next)
		switch {
		case !n.exists:
			return false
		case n.symlink:
			hops++
			if hops > maxSymlinkHops {
				return false
			}
			if path.IsAbs(n.target) {
				cur = "/"
			}
			names = append(strings.Split(n.target, "/"), names...)
		case n.dir:
			cur = next
		case len(names) > 0:
			// A file where the path needs a directory.
			return false
		default:
			return n.executable
		}
	}
	return false
}

// lstat returns what the action sees at p, an absolute, clean path.
func (v *sandboxView) lstat(p string) sandboxNode {
	if v.inputRoot != "" {
		// The input tree hides the root file system below inputRoot.
		if p == v.inputRoot || strings.HasPrefix(p, v.inputRoot+"/") {
			return v.lstatInput(strings.TrimPrefix(strings.TrimPrefix(p, v.inputRoot), "/"))
		}

		// The system file systems hold no programs.
		for _, mp := range systemMountPoints {
			if p == mp {
				return sandboxNode{exists: true, dir: true}
			}
			if strings.HasPrefix(p, mp+"/") {
				return sandboxNode{}
			}
		}

		// The sandbox creates the directories down to inputRoot.
		if strings.HasPrefix(v.inputRoot, p+"/") {
			return sandboxNode{exists: true, dir: true}
		}
	}

	// Look the path up in the root file system.
	hostPath := filepath.Join(v.root, filepath.FromSlash(p))
	fi, err := os.Lstat(hostPath)
	if err != nil {
		return sandboxNode{}
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(hostPath)
		if err != nil {
			return sandboxNode{}
		}
		return sandboxNode{exists: true, symlink: true, target: filepath.ToSlash(target)}
	case fi.IsDir():
		return sandboxNode{exists: true, dir: true}
	case fi.Mode().IsRegular():
		return sandboxNode{exists: true, executable: fi.Mode()&0o111 != 0}
	default:
		// A special file, which can't be a program.
		return sandboxNode{exists: true}
	}
}

// lstatInput returns what the input tree has at rel, a clean relative path.
func (v *sandboxView) lstatInput(rel string) sandboxNode {
	if rel == "" {
		return sandboxNode{exists: true, dir: true}
	}
	if v.trie == nil {
		return sandboxNode{}
	}

	// A directory has a key of its own.
	if _, ok := v.trie.Get([]byte(rel + "/")); ok {
		return sandboxNode{exists: true, dir: true}
	}

	// Look for a file or symlink in the parent directory.
	parentKey := ""
	if dir := path.Dir(rel); dir != "." {
		parentKey = dir + "/"
	}
	parent, ok := v.trie.Get([]byte(parentKey))
	if !ok {
		return sandboxNode{}
	}
	base := path.Base(rel)
	if i := slices.IndexFunc(parent.Files, func(f model.KajiyaFile) bool { return f.Name == base }); i >= 0 {
		return sandboxNode{exists: true, executable: parent.Files[i].Executable}
	}
	if i := slices.IndexFunc(parent.Symlinks, func(s model.KajiyaSymlink) bool { return s.Name == base }); i >= 0 {
		return sandboxNode{exists: true, symlink: true, target: parent.Symlinks[i].Target}
	}
	return sandboxNode{}
}

// defaultWindowsPathExt is the PATHEXT list used on Windows when neither the
// action nor the host environment sets one, matching os/exec.
var defaultWindowsPathExt = []string{".com", ".exe", ".bat", ".cmd"}

// resolveWindowsProgram resolves a bare program name in action.Args[0] on
// Windows using PATH and PATHEXT, returning "" if it has a separator or drive.
func resolveWindowsProgram(action *model.Action, workDir string) (string, error) {
	name := action.Args[0]
	if name == "" || name == "." || name == ".." {
		return "", model.InvalidActionErrorf("invalid program name %q", name)
	}
	if strings.ContainsAny(name, `:\/`) {
		return "", nil
	}

	// Take the action's PATH and PATHEXT, falling back to the host's.
	pathValue, pathSet := "", false
	pathExtValue, pathExtSet := "", false
	for _, v := range action.EnvVars {
		switch {
		case strings.EqualFold(v.Name, "PATH"):
			pathValue = v.Value
			pathSet = true
		case strings.EqualFold(v.Name, "PATHEXT"):
			pathExtValue = v.Value
			pathExtSet = true
		}
	}
	if !pathSet {
		pathValue = os.Getenv("PATH")
	}
	if !pathExtSet {
		pathExtValue = os.Getenv("PATHEXT")
	}
	exts := parseWindowsPathExt(pathExtValue)

	// Return the first entry that holds the program.
	hasExt := strings.Contains(name, ".")
	for dir := range strings.SplitSeq(pathValue, ";") {
		dir = strings.ReplaceAll(dir, `"`, "")
		if dir == "" {
			continue
		}
		searchDir := dir
		if !filepath.IsAbs(searchDir) {
			searchDir = filepath.Join(workDir, searchDir)
		}
		candidate := filepath.Join(searchDir, name)
		if hasExt && isRegularFile(candidate) {
			return candidate, nil
		}
		for _, ext := range exts {
			if p := candidate + ext; isRegularFile(p) {
				return p, nil
			}
		}
	}
	return "", model.InvalidActionErrorf("program %q not found in PATH %q", name, pathValue)
}

// parseWindowsPathExt parses a semicolon-separated PATHEXT value into
// dot-prefixed lowercase extensions, defaulting to defaultWindowsPathExt.
func parseWindowsPathExt(val string) []string {
	var exts []string
	for ext := range strings.SplitSeq(strings.ToLower(val), ";") {
		if ext == "" {
			continue
		}
		if ext[0] != '.' {
			ext = "." + ext
		}
		exts = append(exts, ext)
	}
	if len(exts) == 0 {
		return defaultWindowsPathExt
	}
	return exts
}

// isRegularFile reports whether p exists (following symlinks) and is not a
// directory.
func isRegularFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}
