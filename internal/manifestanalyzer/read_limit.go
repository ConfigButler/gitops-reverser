// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"path"
)

// What the operator reads of one file. A repository holds more than manifests: images, videos,
// archives, data sets. None of those is worth a controller's memory, so a file is read only when its
// name says it can hold manifests, or when a build or the writer asks for it by name, and never past
// these limits.
const (
	// MaxManifestBytes is the largest YAML or JSON file that is read. It is far above what one object
	// can be (etcd refuses one over 1.5 MiB), so it bounds files of many documents, such as an
	// install bundle of CustomResourceDefinitions. Argo CD's repo server has the same default for
	// all manifests of a directory together.
	MaxManifestBytes = 10 << 20
	// MaxInputBytes is the largest file of any other kind that is read. A build names such a file as
	// a generator's input, and the API server refuses a ConfigMap or Secret over 1 MiB, so a larger
	// one can never be a working input.
	MaxInputBytes = 1 << 20
)

// MayHoldManifests reports a file that can hold manifests by its name: YAML, or JSON, which
// kustomize and Argo CD read as well.
func MayHoldManifests(p string) bool {
	switch path.Ext(p) {
	case ".yaml", ".yml", ".json":
		return true
	}
	return false
}

// MaxFileBytes is the most the operator reads of the file at p.
func MaxFileBytes(p string) int64 {
	if MayHoldManifests(p) {
		return MaxManifestBytes
	}
	return MaxInputBytes
}

// FileTooLargeError says a file is larger than the operator reads. Reading it again gives the same
// answer until the file changes.
type FileTooLargeError struct {
	Size, Limit int64
}

func (e *FileTooLargeError) Error() string {
	return fmt.Sprintf("the file is %s, more than the %s GitOps Reverser reads of one",
		mebibytes(e.Size), mebibytes(e.Limit))
}

// IsFileTooLarge reports whether err says a file is larger than the operator reads.
func IsFileTooLarge(err error) bool {
	var tooLarge *FileTooLargeError
	return errors.As(err, &tooLarge)
}

// mebibytes words a size in MiB, rounded up to a tenth: a file one byte over a limit reads as more.
func mebibytes(n int64) string {
	const mib, tenths = 1 << 20, 10
	if n%mib == 0 {
		return fmt.Sprintf("%d MiB", n/mib)
	}
	return fmt.Sprintf("%.1f MiB", math.Ceil(float64(n)*tenths/mib)/tenths)
}

// ReadFileFS reads the file at p of fsys within its limit (MaxFileBytes), and reads nothing of a
// larger one.
func ReadFileFS(fsys fs.FS, p string) ([]byte, error) {
	info, err := fs.Stat(fsys, p)
	if err != nil {
		return nil, err
	}
	if limit := MaxFileBytes(p); info.Size() > limit {
		return nil, &FileTooLargeError{Size: info.Size(), Limit: limit}
	}
	return fs.ReadFile(fsys, p)
}

// ReadWithin reads r, whose content is size bytes long, unless that is more than limit. A content
// that turns out longer than its size said, such as a file still being written, is refused once it
// passes the limit.
func ReadWithin(r io.Reader, size, limit int64) ([]byte, error) {
	if size > limit {
		return nil, &FileTooLargeError{Size: size, Limit: limit}
	}
	content, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > limit {
		return nil, &FileTooLargeError{Size: int64(len(content)), Limit: limit}
	}
	return content, nil
}
