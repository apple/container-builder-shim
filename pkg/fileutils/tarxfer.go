//===----------------------------------------------------------------------===//
// Copyright © 2025-2026 Apple Inc. and the container-builder-shim project authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//   https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//===----------------------------------------------------------------------===//

package fileutils

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/apple/container-builder-shim/pkg/stream"
)

const DockerfileStaging = ".com.apple.container"

// Receiver streams a tar archive from the macOS host, stores it in a
// content-addressed cache under cacheBase, unpacks it, and walks the result.
//
// Symlinks are unpacked as real OS symlinks (os.Symlink). filepath.Walk does
// not follow them, so they appear in the walked tree with their Linkname
// intact. BuildKit decides at COPY/ADD time whether to dereference them based
// on its own copy semantics.
//
// If the cache directory for the tar's content hash already exists the
// download is skipped and the cached tree is used directly.
type Receiver struct {
	demux     *stream.Demultiplexer
	cacheBase string
}

func NewTarReceiver(cacheBase string, demux *stream.Demultiplexer) *Receiver {
	return &Receiver{demux: demux, cacheBase: cacheBase}
}

func (r *Receiver) Receive(ctx context.Context, dockerfile []byte, dockerignore []byte, fn fs.WalkDirFunc) (string, error) {
	errCh := make(chan error, 1)
	hashCh := make(chan string, 1)
	dataCh := make(chan []byte)
	go startTar(r.demux, errCh, hashCh, dataCh)

	checksum, err := readTarHash(ctx, errCh, hashCh)
	if err != nil {
		return "", err
	}

	cacheDir := filepath.Join(r.cacheBase, checksum)

	cached, err := checkCache(cacheDir, r.cacheBase)
	if err != nil {
		return "", err
	}

	header, err := readTarHeader(ctx, errCh, dataCh)
	if err != nil {
		return "", err
	}

	// Concurrent receives of the same content share a checksum, so the tar
	// is streamed into a file unique to this receive rather than a shared
	// <hash>.tar that another receive could truncate or remove.
	var tarFile *os.File
	var body io.Writer
	if !cached {
		tarFile, err = os.CreateTemp(r.cacheBase, checksum+".*.tar")
		if err != nil {
			return "", err
		}
		defer func() {
			_ = tarFile.Close()
			_ = os.Remove(tarFile.Name())
		}()
		if _, err := tarFile.Write(header); err != nil {
			return "", err
		}
		body = tarFile
	}

	full, err := readTarBody(ctx, errCh, dataCh, body)
	if err != nil {
		return "", err
	}

	if !cached && full {
		if err := tarFile.Close(); err != nil {
			return "", err
		}
		if err := unpackToCache(ctx, tarFile.Name(), r.cacheBase, cacheDir, checksum); err != nil {
			return "", err
		}
	}

	if len(dockerignore) > 0 {
		if err := stageDockerfiles(ctx, cacheDir, dockerfile, dockerignore); err != nil {
			return "", err
		}
	}

	return checksum, filepath.Walk(cacheDir, func(p string, info os.FileInfo, _ error) error {
		rel, err := filepath.Rel(cacheDir, p)
		if err != nil || rel == "." {
			return err
		}
		if info.Mode().IsRegular() || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			linkName := ""
			if info.Mode()&os.ModeSymlink != 0 {
				target, err := os.Readlink(p)
				if err != nil {
					return err
				}
				linkName = target
			}
			return fn(rel, fs.FileInfoToDirEntry(&FileInfo{
				NameVal:    rel,
				SizeVal:    info.Size(),
				ModeVal:    info.Mode(),
				ModTimeVal: info.ModTime(),
				IsDirVal:   info.IsDir(),
				LinkName:   linkName,
			}), nil)
		}
		return nil
	})
}

func startTar(demux *stream.Demultiplexer, errCh chan<- error, hashCh chan<- string, dataCh chan<- []byte) {
	defer close(errCh)
	defer close(hashCh)
	defer close(dataCh)

	for {
		resp, err := demux.Recv()
		if err != nil {
			if err == io.EOF || strings.Contains(err.Error(), "EOF") || strings.Contains(err.Error(), "transport is closing") {
				errCh <- nil
				return
			}
			errCh <- err
			return
		}
		if bt := resp.GetBuildTransfer(); bt != nil {
			if errMsg, ok := bt.Metadata["error"]; ok {
				errCh <- fmt.Errorf("server error in TAR mode: %s", errMsg)
				return
			}

			if hash, ok := bt.Metadata["hash"]; ok {
				hashCh <- hash
				continue
			}

			dataCh <- bt.Data
			if bt.Complete {
				errCh <- nil
				return
			}
			continue
		}
		if it := resp.GetImageTransfer(); it != nil {
			if errMsg, ok := it.Metadata["error"]; ok {
				errCh <- fmt.Errorf("server error in TAR mode: %s", errMsg)
				return
			}
			dataCh <- it.Data
			if it.Complete {
				errCh <- nil
				return
			}
			continue
		}
		errCh <- fmt.Errorf("tar stream: unexpected packet type")
	}
}

func readTarHash(ctx context.Context, errCh <-chan error, hashCh <-chan string) (string, error) {
	select {
	case h, ok := <-hashCh:
		if !ok {
			if e := <-errCh; e != nil {
				return "", e
			}
			return "", fmt.Errorf("hash channel closed, no hash received")
		}
		return h, nil
	case e := <-errCh:
		return "", e
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func readTarHeader(ctx context.Context, errCh <-chan error, dataCh <-chan []byte) ([]byte, error) {
	select {
	case d, ok := <-dataCh:
		if !ok {
			if e := <-errCh; e != nil {
				return nil, e
			}
			return nil, fmt.Errorf("data channel closed")
		}
		return d, nil
	case e := <-errCh:
		return nil, e
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// readTarBody drains the remaining tar data. If w is nil (cache hit) the data
// is discarded.
func readTarBody(ctx context.Context, errCh <-chan error, dataCh <-chan []byte, w io.Writer) (bool, error) {
	for {
		select {
		case d, ok := <-dataCh:
			if !ok {
				return true, nil
			}
			if w != nil {
				if _, wErr := w.Write(d); wErr != nil {
					return false, wErr
				}
			}
		case e := <-errCh:
			if e != nil {
				return false, e
			}
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

func checkCache(cachePath, basePath string) (bool, error) {
	if fi, err := os.Stat(cachePath); err == nil && fi.IsDir() {
		return true, nil
	}
	return false, os.MkdirAll(basePath, 0o755)
}

// unpackToCache unpacks tarFile into a temporary directory next to cacheDir
// and renames it into place, so cacheDir is never observed partially
// populated. If another receive installed cacheDir first, its tree has the
// same content: the temporary copy is discarded and the existing one is used.
func unpackToCache(ctx context.Context, tarFile, cacheBase, cacheDir, checksum string) error {
	tmpDir, err := os.MkdirTemp(cacheBase, checksum+".*")
	if err != nil {
		return err
	}
	if err := os.Chmod(tmpDir, 0o755); err != nil {
		_ = os.RemoveAll(tmpDir)
		return err
	}
	if err := unpackTar(ctx, tarFile, tmpDir); err != nil {
		_ = os.RemoveAll(tmpDir)
		return err
	}
	if err := os.Rename(tmpDir, cacheDir); err != nil {
		_ = os.RemoveAll(tmpDir)
		// Renaming a directory onto a non-empty one fails with EEXIST or
		// ENOTEMPTY, both of which match fs.ErrExist.
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return err
	}
	return nil
}

func unpackTar(ctx context.Context, tarFile, dest string) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}

	r, err := os.Open(tarFile)
	if err != nil {
		return err
	}
	defer r.Close()

	tr := tar.NewReader(r)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Name == DockerfileStaging {
			return fmt.Errorf("cannot use reserved path: %s", hdr.Name)
		}
		target := filepath.Join(dest, hdr.Name)
		if !strings.HasPrefix(target, filepath.Clean(dest)+string(os.PathSeparator)) {
			return fmt.Errorf("invalid tar path: %s", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fs.FileMode(hdr.Mode))
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				_ = f.Close()
				return err
			}
			_ = f.Close()
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.RemoveAll(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			linkTarget := filepath.Join(dest, hdr.Linkname)
			_ = os.RemoveAll(target)
			if err := os.Link(linkTarget, target); err != nil {
				return err
			}
		}
	}
	return nil
}

func stageDockerfiles(ctx context.Context, cacheDir string, dockerfile []byte, dockerignore []byte) error {
	staging := filepath.Join(cacheDir, DockerfileStaging)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}

	dockerfilePath := filepath.Join(staging, "Dockerfile")
	f, err := os.OpenFile(dockerfilePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	f.Write(dockerfile)
	f.Close()

	dockerignorePath := filepath.Join(staging, "Dockerfile.dockerignore")
	f, err = os.OpenFile(dockerignorePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	f.Write(dockerignore)
	f.Close()

	return nil
}
