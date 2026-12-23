// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	stdpath "path"
	"runtime"
	"strings"

	"go.chromium.org/build/siso/path"
)

func isDrivePrefix(s string) bool {
	return len(s) == 2 && s[1] == ':' && isDriveLetter(s[0])
}

func isUNCRootPrefix(p string) bool {
	return len(p) >= 2 && p[0] == '/' && p[1] == '/' && (len(p) == 2 || p[2] != '/')
}

func normalizeTreePath(fname path.Path) path.Path {
	if len(fname) >= 2 && fname[:2] == "//" {
		return normalizeTreePathForOS(fname, runtime.GOOS)
	}
	return fname
}

func normalizeTreePathForOS(fname path.Path, goos string) path.Path {
	s := string(fname)
	if strings.HasPrefix(s, "//") && (goos != "windows" || !isUNCRootPrefix(s)) {
		return path.Path("/" + strings.TrimLeft(s, "/"))
	}
	return fname
}

func trimTrailingSlash(p string) string {
	if len(p) == 0 || p[len(p)-1] != '/' {
		return p
	}
	return trimTrailingSlashForOS(p, runtime.GOOS)
}

func trimTrailingSlashForOS(p, goos string) string {
	if !strings.HasSuffix(p, "/") {
		return p
	}
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" {
		if goos == "windows" && p == "//" {
			return "//"
		}
		return "/"
	}
	if goos == "windows" {
		withSlash := p[:len(trimmed)+1]
		if isFilesystemRootForOS(withSlash, goos) {
			return withSlash
		}
	}
	return trimmed
}

func splitSlashRootForOS(s, goos string) (root, rest string, isAbs bool) {
	if goos == "windows" {
		if isUNCRootPrefix(s) {
			after := s[2:]
			if after == "" {
				return "//", "", true
			}
			if len(after) >= 4 && (after[0] == '?' || after[0] == '.') && after[1] == '/' &&
				isDrivePrefix(after[2:4]) && (len(after) == 4 || after[4] == '/') {
				if len(s) == 6 {
					return s + "/", "", true
				}
				return s[:7], strings.TrimLeft(s[7:], "/"), true
			}
			if len(after) >= 5 && (after[0] == '?' || after[0] == '.') && after[1] == '/' &&
				strings.EqualFold(after[2:5], "UNC") && (len(after) == 5 || after[5] == '/') {
				if len(s) == 7 {
					return s[:7], "", true
				}
				return splitTwoSegmentRoot(s, 7, 8)
			}
			return splitTwoSegmentRoot(s, 2, 2)
		}
		if len(s) >= 3 && isDriveLetter(s[0]) && s[1] == ':' && s[2] == '/' {
			return s[:3], strings.TrimLeft(s[3:], "/"), true
		}
	}
	if len(s) > 0 && s[0] == '/' {
		return "/", strings.TrimLeft(s, "/"), true
	}
	return "", s, false
}

func splitTwoSegmentRoot(s string, rootEnd, pos int) (root, rest string, isAbs bool) {
	rem := s[pos:]
	for range 2 {
		if rem == "" {
			return s[:rootEnd], "", true
		}
		seg, after, hasSlash := strings.Cut(rem, "/")
		if seg == "" {
			if strings.TrimLeft(after, "/") == "" {
				return s[:rootEnd], "", true
			}
			return s[:rootEnd], rem, true
		}
		rootEnd = pos + len(seg)
		if !hasSlash {
			return s[:rootEnd], "", true
		}
		pos = rootEnd + 1
		rem = after
	}
	return s[:rootEnd], strings.TrimLeft(rem, "/"), true
}

func isFilesystemRoot(prefix string) bool {
	return isFilesystemRootForOS(prefix, runtime.GOOS)
}

func isFilesystemRootForOS(prefix, goos string) bool {
	if prefix == "" {
		return true
	}
	if goos == "windows" && isDrivePrefix(prefix) {
		return true
	}
	_, rest, ok := splitSlashRootForOS(prefix, goos)
	return ok && rest == ""
}

// isSyntheticRootPrefix reports whether prefix is a virtual root container
// that cannot be Lstat-ed directly (Windows UNC container prefixes like "//",
// "//srv", "//?/UNC", "//?/UNC/srv").
func isSyntheticRootPrefix(prefix string) bool {
	return isSyntheticRootPrefixForOS(prefix, runtime.GOOS)
}

func isSyntheticRootPrefixForOS(prefix, goos string) bool {
	if prefix == "" {
		return true
	}
	if goos != "windows" || !isUNCRootPrefix(prefix) {
		return false
	}
	p := strings.TrimRight(prefix[2:], "/")
	if p == "" {
		return true
	}
	if len(p) >= 5 && (p[0] == '?' || p[0] == '.') && p[1] == '/' &&
		strings.EqualFold(p[2:5], "UNC") && (len(p) == 5 || p[5] == '/') {
		rem := strings.TrimPrefix(p[5:], "/")
		return rem == "" || !strings.Contains(rem, "/")
	}
	return !strings.Contains(p, "/")
}

func osPathFromSlashPrefix(prefix string) string {
	return osPathFromSlashPrefixForOS(prefix, runtime.GOOS)
}

func osPathFromSlashPrefixForOS(prefix, goos string) string {
	if goos != "windows" {
		return prefix
	}
	curPath := strings.ReplaceAll(prefix, "/", `\`)
	if isDrivePrefix(curPath) {
		curPath += `\`
	} else if len(curPath) == 6 && (strings.HasPrefix(curPath, `\\?\`) || strings.HasPrefix(curPath, `\\.\`)) && isDrivePrefix(curPath[4:]) {
		curPath += `\`
	}
	return curPath
}

func hasDotDotSegment(s string) bool {
	for seg := range strings.SplitSeq(s, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func isAtOrAbove(prefix, cleanRoot string) bool {
	return cleanRoot != "" && prefix != "" && path.Path(cleanRoot).HasPrefix(path.Path(prefix))
}

func rewriteRootForSymlink(cleanRoot, prefix, target string) string {
	return rewriteRootForSymlinkForOS(cleanRoot, prefix, target, runtime.GOOS)
}

func rewriteRootForSymlinkForOS(cleanRoot, prefix, target, goos string) string {
	if cleanRoot == "" || cleanRoot == "." || prefix == "" || target == "" {
		return cleanRoot
	}
	root, pre := path.Path(cleanRoot), path.Path(prefix)
	if !root.HasPrefix(pre) {
		return cleanRoot
	}
	updated := resolveSymlinkPrefixForOS(prefix, target, string(root.TrimPrefix(pre)), goos)
	return trimTrailingSlashForOS(updated, goos)
}

func parentSlashPathForOS(p, goos string) string {
	if goos == "windows" && isDrivePrefix(p) {
		return p
	}
	root, rest, isAbs := splitSlashRootForOS(p, goos)
	if !isAbs {
		return stdpath.Dir(strings.TrimRight(p, "/"))
	}
	rest = strings.TrimRight(rest, "/")
	if rest == "" {
		return root
	}
	i := strings.LastIndexByte(rest, '/')
	if i < 0 {
		return root
	}
	parentRest := strings.TrimRight(rest[:i], "/")
	if parentRest == "" {
		return root
	}
	if strings.HasSuffix(root, "/") {
		return root + parentRest
	}
	return root + "/" + parentRest
}

func resolveSymlinkPrefix(prefix, target, rest string) string {
	return resolveSymlinkPrefixForOS(prefix, target, rest, runtime.GOOS)
}

func resolveSymlinkPrefixForOS(prefix, target, rest, goos string) string {
	p, t, r := prefix, target, rest
	if goos == "windows" {
		p = strings.ReplaceAll(p, `\`, "/")
		t = strings.ReplaceAll(t, `\`, "/")
		r = strings.ReplaceAll(r, `\`, "/")
	}
	root, rem, isAbs := splitSlashRootForOS(t, goos)
	base := root
	if isAbs {
		if goos == "windows" && root == "/" && !strings.HasPrefix(t, "//") {
			if prefixRoot, _, prefixAbs := splitSlashRootForOS(p, goos); prefixAbs && prefixRoot != "/" && !isSyntheticRootPrefixForOS(prefixRoot, goos) {
				base = prefixRoot
			}
		}
		t = rem
	} else {
		base = parentSlashPathForOS(p, goos)
	}
	for t != "" {
		elem, after, hasSlash := strings.Cut(t, "/")
		switch elem {
		case "", ".":
		case "..":
			if !isFilesystemRootForOS(base, goos) {
				switch {
				case base == ".":
					base = ".."
				case base == ".." || strings.HasSuffix(base, "/.."):
					base += "/.."
				default:
					base = parentSlashPathForOS(base, goos)
				}
			}
		default:
			goto done
		}
		t = after
		if !hasSlash {
			break
		}
	}
done:
	var b strings.Builder
	b.Grow(len(base) + len(t) + len(r) + 2)
	endsWithSlash := false
	if base != "." && base != "" {
		b.WriteString(base)
		endsWithSlash = base[len(base)-1] == '/'
	}
	for _, part := range [...]string{t, r} {
		for seg := range strings.SplitSeq(part, "/") {
			if seg == "" {
				continue
			}
			if b.Len() > 0 && !endsWithSlash {
				b.WriteByte('/')
			}
			b.WriteString(seg)
			endsWithSlash = false
		}
	}
	if b.Len() == 0 {
		return "."
	}
	return b.String()
}
func resolveSymlinkClean(prefix, target, rest string) path.Path {
	return resolveSymlinkCleanForOS(prefix, target, rest, runtime.GOOS)
}

// isCleanRelativeSlash reports whether s is empty or a clean relative
// slash-separated path with no empty, ".", or ".." segments.
func isCleanRelativeSlash(s string) bool {
	if s == "" {
		return true
	}
	if s[0] == '/' || s[len(s)-1] == '/' {
		return false
	}
	for i := 0; i < len(s); {
		end := strings.IndexByte(s[i:], '/')
		var seg string
		if end < 0 {
			seg = s[i:]
			i = len(s)
		} else {
			seg = s[i : i+end]
			i += end + 1
		}
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// trimLastSegment drops the last slash-separated segment from s.
func trimLastSegment(s string) string {
	if before, _, ok := strings.CutLast(s, "/"); ok {
		return before
	}
	return ""
}

// joinRootSegments joins a non-empty root prefix with clean relative
// slash-separated segments in at most one allocation.
func joinRootSegments(root, base, target, rest string) path.Path {
	n := len(root)
	hasSlash := len(root) > 0 && root[len(root)-1] == '/'
	needSep := !hasSlash
	for _, part := range [...]string{base, target, rest} {
		if part == "" {
			continue
		}
		if needSep {
			n++
		}
		n += len(part)
		needSep = true
	}
	if n == len(root) {
		return path.Path(root)
	}
	var b strings.Builder
	b.Grow(n)
	b.WriteString(root)
	needSep = !hasSlash
	for _, part := range [...]string{base, target, rest} {
		if part == "" {
			continue
		}
		if needSep {
			b.WriteByte('/')
		}
		b.WriteString(part)
		needSep = true
	}
	return path.Path(b.String())
}

func resolveSymlinkCleanForOS(prefix, target, rest, goos string) path.Path {
	p, t, r := prefix, target, rest
	if goos == "windows" {
		p = strings.ReplaceAll(p, `\`, "/")
		t = strings.ReplaceAll(t, `\`, "/")
		r = strings.ReplaceAll(r, `\`, "/")
	}
	root, rem, isAbs := splitSlashRootForOS(t, goos)
	if goos == "windows" && isAbs && root == "/" && !strings.HasPrefix(t, "//") {
		// On Windows, a rooted target without a drive ("\dir") inherits the
		// link's drive or UNC share root instead of dropping it to "/dir".
		if prefixRoot, _, prefixAbs := splitSlashRootForOS(p, goos); prefixAbs && prefixRoot != "/" && !isSyntheticRootPrefixForOS(prefixRoot, goos) {
			root = prefixRoot
		}
	}
	var baseRest string
	prefixClean := true
	if isAbs {
		t = rem
	} else {
		var prefixRest string
		root, prefixRest, isAbs = splitSlashRootForOS(p, goos)
		if !isAbs {
			base := string(path.Path(strings.TrimRight(p, "/")).Dir())
			return path.Path(stdpath.Join(base, t, r))
		}
		if isCleanRelativeSlash(prefixRest) {
			baseRest = trimLastSegment(prefixRest)
		} else {
			prefixClean = false
			baseRest = stdpath.Dir(stdpath.Clean("/" + prefixRest))
		}
	}
	if prefixClean {
		tt := t
		if len(tt) > 0 && tt[len(tt)-1] == '/' {
			tt = strings.TrimRight(tt, "/")
		}
		tb := baseRest
		for len(tt) > 0 {
			switch {
			case tt == ".":
				tt = ""
			case tt == "..":
				tb = trimLastSegment(tb)
				tt = ""
			case strings.HasPrefix(tt, "./"):
				tt = tt[2:]
			case strings.HasPrefix(tt, "../"):
				tb = trimLastSegment(tb)
				tt = tt[3:]
			default:
				goto checkClean
			}
		}
	checkClean:
		if isCleanRelativeSlash(tt) && isCleanRelativeSlash(r) {
			return joinRootSegments(root, tb, tt, r)
		}
	}
	sub := stdpath.Join("/", baseRest, t, r)
	if sub == "/" {
		return path.Path(root)
	}
	if root == "/" {
		return path.Path(sub)
	}
	if strings.HasSuffix(root, "/") {
		return path.Path(root + sub[1:])
	}
	return path.Path(root + sub)
}
