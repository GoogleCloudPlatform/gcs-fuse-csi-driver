/*
Copyright 2026 The Kubernetes Authors.
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package util

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/webhook"
	"golang.org/x/sys/unix"
)

const (
	// EmptyDirVolumesSubdir is the directory inside the gke-gcsfuse-tmp emptyDir
	// that holds per-volume communication subdirectories.
	EmptyDirVolumesSubdir = ".volumes"

	// MaxEmptyDirReadBytes bounds privileged reads of untrusted tenant-writable
	// emptyDir files (e.g., error, kernel-params.json) to prevent memory exhaustion.
	MaxEmptyDirReadBytes = 64 * 1024
)

// ErrSymlinkDetected is returned when a symlink is encountered while traversing
// an untrusted emptyDir path component or opening a leaf file.
var ErrSymlinkDetected = errors.New("security error: symlink detected in emptyDir path")

// IsSymlinkError reports whether err indicates a symlink rejection during
// race-free path traversal.
func IsSymlinkError(err error) bool {
	return errors.Is(err, ErrSymlinkDetected) || errors.Is(err, unix.ELOOP)
}

func validatePathComponent(part string) error {
	if part == "" || part == "." || part == ".." || strings.ContainsRune(part, filepath.Separator) {
		return fmt.Errorf("invalid path component %q", part)
	}
	return nil
}

// SplitDirAtEmptyDirAnchor splits dirPath into a trusted anchor directory and
// the untrusted relative directory components beneath it that must be traversed
// component-by-component with O_NOFOLLOW.
//
// For production paths containing the kubelet-managed emptyDir root
// ("gke-gcsfuse-tmp"), the anchor is the path up to and including that directory.
// If "gke-gcsfuse-tmp" is not present (e.g. in unit tests), ".volumes" is used
// as the start of untrusted components if present; otherwise dirPath itself is
// treated as the anchor with no extra components.
func SplitDirAtEmptyDirAnchor(dirPath string) (string, []string, error) {
	if dirPath == "" {
		return "", nil, errors.New("directory path is empty")
	}

	cleaned := filepath.Clean(dirPath)
	isAbs := filepath.IsAbs(cleaned)
	trimmed := strings.TrimPrefix(cleaned, string(filepath.Separator))
	if trimmed == "" || trimmed == "." {
		return cleaned, nil, nil
	}
	parts := strings.Split(trimmed, string(filepath.Separator))

	buildPath := func(prefix []string) string {
		joined := filepath.Join(prefix...)
		if isAbs {
			return string(filepath.Separator) + joined
		}
		if joined == "" {
			return "."
		}
		return joined
	}

	// Prefer anchoring at the kubelet-created emptyDir mountpoint (gke-gcsfuse-tmp).
	// Scan forward so a static PV named "gke-gcsfuse-tmp" (which produces
	// ".../kubernetes.io~empty-dir/gke-gcsfuse-tmp/.volumes/gke-gcsfuse-tmp") still
	// anchors at the emptyDir root rather than the trailing volume name.
	for i := 0; i < len(parts); i++ {
		if parts[i] == webhook.SidecarContainerTmpVolumeName {
			anchor := buildPath(parts[:i+1])
			rel := parts[i+1:]
			for _, p := range rel {
				if err := validatePathComponent(p); err != nil {
					return "", nil, err
				}
			}
			return anchor, rel, nil
		}
	}

	// Fallback for synthetic paths containing ".volumes" without gke-gcsfuse-tmp.
	for i := 0; i < len(parts); i++ {
		if parts[i] == EmptyDirVolumesSubdir {
			anchor := buildPath(parts[:i])
			rel := parts[i:]
			for _, p := range rel {
				if err := validatePathComponent(p); err != nil {
					return "", nil, err
				}
			}
			return anchor, rel, nil
		}
	}

	return cleaned, nil, nil
}

// OpenDirNoFollow opens anchor as a directory without following symlinks and then
// walks each component in relDirParts using unix.Openat with O_DIRECTORY|O_NOFOLLOW.
// When create is true, missing components in relDirParts are created via unix.Mkdirat
// immediately before opening.
//
// Because every step operates relative to the previously opened directory file
// descriptor, concurrent symlink swaps on intermediate components (such as ".volumes")
// are rejected atomically by the kernel with ELOOP/ENOTDIR (zero TOCTOU window).
//
// Callers are responsible for closing the returned file descriptor via unix.Close.
func OpenDirNoFollow(anchor string, relDirParts []string, create bool, perm uint32) (int, error) {
	if anchor == "" {
		return -1, errors.New("anchor directory path is empty")
	}
	for _, part := range relDirParts {
		if err := validatePathComponent(part); err != nil {
			return -1, err
		}
	}

	curFd, err := unix.Open(anchor, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return -1, fmt.Errorf("%w: anchor %q: %w", ErrSymlinkDetected, anchor, err)
		}
		return -1, fmt.Errorf("failed to open anchor directory %q: %w", anchor, err)
	}

	curPath := anchor
	for _, part := range relDirParts {
		nextPath := filepath.Join(curPath, part)
		if create {
			if mkErr := unix.Mkdirat(curFd, part, perm); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
				_ = unix.Close(curFd)
				return -1, fmt.Errorf("failed to create directory %q: %w", nextPath, mkErr)
			}
		}

		nextFd, openErr := unix.Openat(curFd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr != nil {
			if errors.Is(openErr, unix.ELOOP) {
				_ = unix.Close(curFd)
				return -1, fmt.Errorf("%w: path %q: %w", ErrSymlinkDetected, nextPath, openErr)
			}
			// On some Linux kernels, openat(..., O_DIRECTORY|O_NOFOLLOW) returns ENOTDIR
			// when the entry is a symlink. Distinguish a symlink via fstatat on the
			// pinned parent fd so callers reliably get ErrSymlinkDetected.
			if errors.Is(openErr, unix.ENOTDIR) {
				var st unix.Stat_t
				if statErr := unix.Fstatat(curFd, part, &st, unix.AT_SYMLINK_NOFOLLOW); statErr == nil && (st.Mode&unix.S_IFMT) == unix.S_IFLNK {
					_ = unix.Close(curFd)
					return -1, fmt.Errorf("%w: path %q: %w", ErrSymlinkDetected, nextPath, unix.ELOOP)
				}
			}
			_ = unix.Close(curFd)
			return -1, fmt.Errorf("failed to open directory %q: %w", nextPath, openErr)
		}

		_ = unix.Close(curFd)
		curFd = nextFd
		curPath = nextPath
	}

	return curFd, nil
}

// OpenEmptyDirVolume opens (and optionally creates) both ".volumes" and
// ".volumes/<volumeName>" beneath the pod's gke-gcsfuse-tmp emptyDir root using
// component-wise O_NOFOLLOW traversal, returning pinned directory file
// descriptors for both directories along with the volume's emptyDir base path.
//
// Callers must close both returned file descriptors via unix.Close.
func OpenEmptyDirVolume(targetPath string, create bool) (volumesFd, volDirFd int, emptyDirBasePath string, err error) {
	_, volumeName, err := ParsePodIDVolumeFromTargetpath(targetPath)
	if err != nil {
		return -1, -1, "", fmt.Errorf("failed to parse volume name from target path %q: %w", targetPath, err)
	}
	if err := validatePathComponent(volumeName); err != nil {
		return -1, -1, "", fmt.Errorf("invalid volume name in target path %q: %w", targetPath, err)
	}

	emptyDirBasePath = emptyReplacementRegexp.ReplaceAllString(targetPath, fmt.Sprintf("kubernetes.io~empty-dir/%v/%v/$1", webhook.SidecarContainerTmpVolumeName, EmptyDirVolumesSubdir))
	emptyDirRoot := filepath.Dir(filepath.Dir(emptyDirBasePath))

	if create {
		if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
			return -1, -1, "", fmt.Errorf("mkdir failed for emptyDir root %q: %w", emptyDirRoot, err)
		}
	}

	volumesFd, err = OpenDirNoFollow(emptyDirRoot, []string{EmptyDirVolumesSubdir}, create, 0o750)
	if err != nil {
		return -1, -1, "", fmt.Errorf("failed to open emptyDir volumes directory for %q: %w", emptyDirBasePath, err)
	}

	if create {
		if mkErr := unix.Mkdirat(volumesFd, volumeName, 0o750); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
			_ = unix.Close(volumesFd)
			return -1, -1, "", fmt.Errorf("failed to create volume directory %q: %w", emptyDirBasePath, mkErr)
		}
	}

	volDirFd, openErr := unix.Openat(volumesFd, volumeName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if openErr != nil {
		if errors.Is(openErr, unix.ELOOP) {
			_ = unix.Close(volumesFd)
			return -1, -1, "", fmt.Errorf("%w: path %q: %w", ErrSymlinkDetected, emptyDirBasePath, openErr)
		}
		if errors.Is(openErr, unix.ENOTDIR) {
			var st unix.Stat_t
			if statErr := unix.Fstatat(volumesFd, volumeName, &st, unix.AT_SYMLINK_NOFOLLOW); statErr == nil && (st.Mode&unix.S_IFMT) == unix.S_IFLNK {
				_ = unix.Close(volumesFd)
				return -1, -1, "", fmt.Errorf("%w: path %q: %w", ErrSymlinkDetected, emptyDirBasePath, unix.ELOOP)
			}
		}
		_ = unix.Close(volumesFd)
		return -1, -1, "", fmt.Errorf("failed to open volume directory %q: %w", emptyDirBasePath, openErr)
	}

	return volumesFd, volDirFd, emptyDirBasePath, nil
}

// SafeUnlinkAt unlinks fileName directly inside an already-pinned directory
// descriptor using unix.Unlinkat. Missing files (ENOENT) are ignored.
func SafeUnlinkAt(dirFd int, fileName string) error {
	if err := validatePathComponent(fileName); err != nil {
		return err
	}
	if err := unix.Unlinkat(dirFd, fileName, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("failed to unlink %q: %w", fileName, err)
	}
	return nil
}

// SafeReadFileNoFollow reads filePath without following symlinks on any untrusted
// directory component below the emptyDir anchor or on the leaf file itself.
// It also refuses non-regular files (such as FIFOs or devices) and caps reads at
// maxBytes (defaulting to MaxEmptyDirReadBytes if maxBytes <= 0).
func SafeReadFileNoFollow(filePath string, maxBytes int64) ([]byte, error) {
	if filePath == "" {
		return nil, errors.New("file path is empty")
	}
	if maxBytes <= 0 {
		maxBytes = MaxEmptyDirReadBytes
	}

	dirPath := filepath.Dir(filePath)
	leaf := filepath.Base(filePath)
	if err := validatePathComponent(leaf); err != nil {
		return nil, fmt.Errorf("invalid file path %q: %w", filePath, err)
	}

	anchor, relDirParts, err := SplitDirAtEmptyDirAnchor(dirPath)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve anchor for %q: %w", filePath, err)
	}

	parentFd, err := OpenDirNoFollow(anchor, relDirParts, false, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(parentFd)

	// O_NONBLOCK prevents blocking indefinitely if an attacker plants a FIFO/named pipe.
	fd, err := unix.Openat(parentFd, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%w: file %q: %w", ErrSymlinkDetected, filePath, err)
		}
		return nil, fmt.Errorf("failed to open file %q: %w", filePath, err)
	}

	f := os.NewFile(uintptr(fd), filePath)
	defer f.Close()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("failed to stat file %q: %w", filePath, err)
	}
	if (st.Mode & unix.S_IFMT) != unix.S_IFREG {
		return nil, fmt.Errorf("security error: path %q is not a regular file", filePath)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read file %q: %w", filePath, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds maximum allowed size of %d bytes", filePath, maxBytes)
	}

	return data, nil
}

// SafeUnlinkFileNoFollow unlinks filePath via unix.Unlinkat relative to a pinned
// directory descriptor traversed with O_NOFOLLOW on every untrusted component.
// Missing directories or files return nil. Symlinks on intermediate components
// return ErrSymlinkDetected without unlinking any target.
func SafeUnlinkFileNoFollow(filePath string) error {
	if filePath == "" {
		return errors.New("file path is empty")
	}

	dirPath := filepath.Dir(filePath)
	leaf := filepath.Base(filePath)
	if err := validatePathComponent(leaf); err != nil {
		return fmt.Errorf("invalid file path %q: %w", filePath, err)
	}

	anchor, relDirParts, err := SplitDirAtEmptyDirAnchor(dirPath)
	if err != nil {
		return fmt.Errorf("failed to resolve anchor for %q: %w", filePath, err)
	}

	parentFd, err := OpenDirNoFollow(anchor, relDirParts, false, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer unix.Close(parentFd)

	if err := unix.Unlinkat(parentFd, leaf, 0); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("failed to unlink file %q: %w", filePath, err)
	}

	return nil
}
