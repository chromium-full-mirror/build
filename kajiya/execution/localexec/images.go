// Copyright 2024 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package localexec

import (
	"archive/tar"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sync/singleflight"

	"go.chromium.org/build/kajiya/execution/model"
)

// wellKnownMountPoints lists the directories at which the sandbox mounts
// file systems in a container image for an action at the default input
// root. An image that has all of them needs no per-action layer of mount
// points for such an action.
var wellKnownMountPoints = append(slices.Clone(systemMountPoints), model.DefaultInputRootAbsolutePath)

// ImageRepository represents a repository for managing container images.
// It uses Docker to fetch and extract container images for actions.
type ImageRepository struct {
	// Base directory for all images
	baseDir string

	// Path to the `docker` executable. May be empty if docker isn't installed;
	// in that case, FetchImage returns an error and actions without a container
	// image still work.
	dockerPath string
	dockerErr  error

	// Synchronization mechanism to prevent multiple concurrent downloads of the same image.
	imageGroup singleflight.Group
}

// NewImageRepository creates a new image repository with the given base directory.
// A missing docker executable is not a fatal error: we only need docker when an
// action actually requests a container image, so we defer the failure to FetchImage.
func NewImageRepository(baseDir string) (*ImageRepository, error) {
	if baseDir == "" {
		return nil, fmt.Errorf("baseDir must not be empty")
	}

	if err := os.Mkdir(baseDir, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("failed to create directory %q: %w", baseDir, err)
	}

	dockerPath, dockerErr := exec.LookPath("docker")
	return &ImageRepository{
		baseDir:    baseDir,
		dockerPath: dockerPath,
		dockerErr:  dockerErr,
	}, nil
}

// FetchImage fetches the container image for the given action and extracts it into the image directory.
// It returns the path to the extracted image.
func (r *ImageRepository) FetchImage(containerImage string) (string, error) {
	if r.dockerPath == "" {
		return "", fmt.Errorf("container image requested, but docker executable is not available: %w", r.dockerErr)
	}

	// Verify that the image URL starts with "docker://" and strip it.
	if !strings.HasPrefix(containerImage, "docker://") {
		return "", fmt.Errorf("container image URL %q must start with docker://", containerImage)
	}
	containerImage = strings.TrimPrefix(containerImage, "docker://")

	// Ensure that the image URL has a valid @sha256 suffix and extract it.
	if !strings.Contains(containerImage, "@sha256:") {
		return "", fmt.Errorf("container image URL %q must have a @sha256 suffix", containerImage)
	}
	containerHash := containerImage[strings.LastIndex(containerImage, "@sha256:")+len("@sha256:"):]
	if h, err := hex.DecodeString(containerHash); err != nil || len(h) != 32 {
		return "", fmt.Errorf("container image hash %q must be a valid SHA256 hash", containerHash)
	}

	// Fetch the image if we don't have it yet.
	imagePath, err, _ := r.imageGroup.Do(containerHash, func() (any, error) {
		// Check if we already have the image.
		imagePath := filepath.Join(r.baseDir, containerHash)
		if _, err := os.Stat(imagePath); err == nil {
			return imagePath, nil
		}

		// Create a container for the image required by the action.
		c := exec.Command(r.dockerPath, "create", containerImage)
		out, err := c.Output()
		if err != nil {
			// Get the error output from the error by casting it to *exec.ExitError.
			if ee, ok := errors.AsType[*exec.ExitError](err); ok {
				return "", fmt.Errorf("failed to create container: %w: %s", err, ee.Stderr)
			}
			return "", fmt.Errorf("failed to create container: %w", err)
		}
		containerName := strings.TrimSpace(string(out))

		// Delete the container when we're done.
		defer func() {
			c := exec.Command(r.dockerPath, "rm", containerName)
			if _, err := c.Output(); err != nil {
				if ee, ok := errors.AsType[*exec.ExitError](err); ok {
					slog.Error("failed to remove container", "error", err, "stderr", ee.Stderr)
				} else {
					slog.Error("failed to remove container", "error", err)
				}
			}
		}()

		// Export the container and extracts the generated tar archive into to a
		// subdirectory of our image directory using Go's archive/tar package.
		tmpImagePath, err := os.MkdirTemp(r.baseDir, containerHash+".tmp-*")
		if err != nil {
			return "", fmt.Errorf("failed to create temporary image directory: %w", err)
		}
		defer func() {
			if err := os.RemoveAll(tmpImagePath); err != nil {
				slog.Error("failed to remove temporary image directory", "path", tmpImagePath, "error", err)
			}
		}()

		c = exec.Command(r.dockerPath, "export", containerName)
		stdout, err := c.StdoutPipe()
		if err != nil {
			return "", fmt.Errorf("failed to get stdout pipe: %w", err)
		}
		if err := c.Start(); err != nil {
			return "", fmt.Errorf("failed to start command: %w", err)
		}
		if err := extractTar(stdout, tmpImagePath); err != nil {
			return "", fmt.Errorf("failed to extract tar archive: %w", err)
		}
		if err := c.Wait(); err != nil {
			return "", fmt.Errorf("failed to wait for command: %w", err)
		}

		// Pre-create well-known mount points before publishing so actions avoid an extra overlay layer.
		if err := addMountPointsToImage(tmpImagePath, wellKnownMountPoints); err != nil {
			slog.Warn("failed to add mount points to container image", "image", containerImage, "path", imagePath, "error", err)
		}

		// If we got here, we successfully extracted the image, so we can move it to its
		// final location.
		if err := os.Rename(tmpImagePath, imagePath); err != nil {
			return "", fmt.Errorf("failed to rename image directory: %w", err)
		}

		return imagePath, nil
	})
	if err != nil {
		return "", err
	}
	return imagePath.(string), nil
}

// addMountPointsToImage creates missing mountPoints directories (mode 0755)
// in an unpublished imageDir without modifying existing entries or following
// symlinks or other non-directories.
func addMountPointsToImage(imageDir string, mountPoints []string) error {
	for _, mp := range mountPoints {
		// Follow mp down the image to the first name that the image lacks,
		// and skip mp if a non-directory is in the way.
		names := pathNames(mp)
		n, err := existingDirs(imageDir, names)
		if _, ok := errors.AsType[*nonDirError](err); ok {
			continue
		}
		if err != nil {
			return err
		}

		// Create the missing directories from the top. Chmod overrides the
		// umask, which Mkdir applies.
		for i := n; i < len(names); i++ {
			dir := filepath.Join(imageDir, filepath.Join(names[:i+1]...))
			if err := os.Mkdir(dir, 0755); err != nil {
				return err
			}
			if err := os.Chmod(dir, 0755); err != nil {
				return err
			}
		}
	}
	return nil
}

// extractTar extracts the given tar archive into the given directory.
func extractTar(archive io.ReadCloser, destDir string) error {
	defer func() {
		// Safe to ignore errors here, because we're just reading from the archive.
		_ = archive.Close()
	}()

	// Create a new tar reader.
	tr := tar.NewReader(archive)

	// Extract each file in the archive.
	for {
		hdr, err := tr.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("failed to read tar header: %w", err)
		}

		// Ensure that the file is not outside the destination directory.
		if !filepath.IsLocal(hdr.Name) {
			return fmt.Errorf("tar file %q points outside of destination directory", hdr.Name)
		}

		// Create the right type of file.
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(filepath.Join(destDir, hdr.Name), 0755); err != nil {
				return fmt.Errorf("failed to create directory: %w", err)
			}
		case tar.TypeReg:
			f, err := os.Create(filepath.Join(destDir, hdr.Name))
			if err != nil {
				return fmt.Errorf("failed to create file: %w", err)
			}
			if _, err := io.Copy(f, tr); err != nil {
				return fmt.Errorf("failed to copy file contents: %w", err)
			}
			if err := f.Close(); err != nil {
				return fmt.Errorf("failed to close file: %w", err)
			}
		case tar.TypeLink:
			if !filepath.IsLocal(hdr.Linkname) {
				return fmt.Errorf("hardlink %q -> %q in tar file points outside of destination directory", hdr.Name, hdr.Linkname)
			}
			if err := os.Link(filepath.Join(destDir, hdr.Linkname), filepath.Join(destDir, hdr.Name)); err != nil {
				return fmt.Errorf("failed to create hard link: %w", err)
			}
		case tar.TypeSymlink:
			if err := os.Symlink(hdr.Linkname, filepath.Join(destDir, hdr.Name)); err != nil {
				return fmt.Errorf("failed to create symlink: %w", err)
			}
		default:
			return fmt.Errorf("unknown tar header type: %v", hdr.Typeflag)
		}

		// If the file has a mode, set it.
		if hdr.Mode != 0 && hdr.Typeflag != tar.TypeSymlink {
			if err := os.Chmod(filepath.Join(destDir, hdr.Name), os.FileMode(hdr.Mode)); err != nil {
				return fmt.Errorf("failed to set mode: %w", err)
			}
		}

		// If the file has a mtime, set it.
		if !hdr.ModTime.IsZero() && hdr.Typeflag != tar.TypeSymlink {
			if err := os.Chtimes(filepath.Join(destDir, hdr.Name), hdr.ModTime, hdr.ModTime); err != nil {
				return fmt.Errorf("failed to set mtime: %w", err)
			}
		}
	}

	return nil
}
