package packaging

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// maxSymlinkHops bounds how many symlinks one resolution follows, so that a
// cycle of links is refused instead of resolved forever.
const maxSymlinkHops = 40

var errEscapesInstallationDirectory = errors.New("leads outside the installation directory")

// archiveLayout tracks the symlinks an archive has extracted so far, keyed by
// where each one actually lies within the installation directory, so that
// names and symlink targets can be resolved the way the file system will
// resolve them rather than lexically. A lexical check alone would accept
// "a/up -> .." followed by "a/up/b -> ..", which plants b -> .. at the top of
// the installation directory.
type archiveLayout struct {
	symlinks map[string]string // location (slash separated, relative) -> target
}

func newArchiveLayout() *archiveLayout {
	return &archiveLayout{symlinks: make(map[string]string)}
}

// place returns where an entry called name actually lies, following the
// symlinks extracted so far in its directory components.
func (this *archiveLayout) place(name string) (string, error) {
	name = filepath.ToSlash(name)
	dir, err := this.resolve("", path.Dir(name), new(int))
	if err != nil {
		return "", fmt.Errorf("archive entry %q %w", name, err)
	}
	return path.Join(dir, path.Base(name)), nil
}

// addFile records that a regular file now lies at location (replacing any
// symlink that was there).
func (this *archiveLayout) addFile(location string) {
	delete(this.symlinks, location)
}

// addSymlink checks that a symlink at location pointing to target resolves
// within the installation directory, given the symlinks extracted so far, and
// records it.
func (this *archiveLayout) addSymlink(location, target string) error {
	if err := this.checkSymlink(location, target); err != nil {
		return err
	}
	this.symlinks[location] = filepath.ToSlash(target)
	return nil
}

// verify checks every extracted symlink again against the complete layout: a
// symlink that resolved within the installation directory when it was
// extracted can lead outside it once a later entry turns one of the
// components of its target into a symlink ("x -> c/.." followed by "c -> .").
func (this *archiveLayout) verify() error {
	for location, target := range this.symlinks {
		if err := this.checkSymlink(location, target); err != nil {
			return err
		}
	}
	return nil
}

func (this *archiveLayout) checkSymlink(location, target string) error {
	if _, err := this.resolve(path.Dir(location), target, new(int)); err != nil {
		return fmt.Errorf("archive symlink %q -> %q %w", location, target, err)
	}
	return nil
}

// resolve follows rel from dir (both slash separated and relative to the
// installation directory) through the known symlinks and returns where it
// leads. Components that are not known symlinks are taken as they are; a ".."
// that would climb above the installation directory is refused.
func (this *archiveLayout) resolve(dir, rel string, hops *int) (string, error) {
	if path.IsAbs(rel) || filepath.IsAbs(rel) {
		return "", errEscapesInstallationDirectory
	}
	var resolved []string
	if dir != "." && dir != "" {
		resolved = strings.Split(dir, "/")
	}
	for part := range strings.SplitSeq(rel, "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(resolved) == 0 {
				return "", errEscapesInstallationDirectory
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		current := strings.Join(resolved, "/")
		target, isSymlink := this.symlinks[path.Join(current, part)]
		if !isSymlink {
			resolved = append(resolved, part)
			continue
		}
		if *hops++; *hops > maxSymlinkHops {
			return "", errors.New("passes through too many symlinks")
		}
		next, err := this.resolve(current, target, hops)
		if err != nil {
			return "", err
		}
		resolved = nil
		if next != "" {
			resolved = strings.Split(next, "/")
		}
	}
	return strings.Join(resolved, "/"), nil
}
