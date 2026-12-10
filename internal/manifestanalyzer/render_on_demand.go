// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"strings"

	"sigs.k8s.io/kustomize/api/resmap"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// Files on demand: a tree can name a file without holding its content (FileChange.Blob). The
// renderer then knows the file is there, and reads it only when a build opens it. What a build
// opens is kustomize's own answer, so no list of kustomization fields decides which files are read:
// a ConfigMap input, a patch with an odd extension and an OpenAPI schema all arrive the same way.

// fileLookup is the content of a file of the tree by slash path, and whether the tree holds it. A
// file that cannot be read is held, with no content. Nil holds nothing.
type fileLookup func(p string) ([]byte, bool)

// lookupIn looks files up in a map.
func lookupIn(tree map[string][]byte) fileLookup {
	return func(p string) ([]byte, bool) {
		content, ok := tree[p]
		return content, ok
	}
}

func (l fileLookup) get(p string) ([]byte, bool) {
	if l == nil {
		return nil, false
	}
	return l(p)
}

// file is the content of a file of the renderer's tree, read now when the tree only names it.
func (r *TreeRenderer) file(p string) ([]byte, bool) {
	if blob, ok := r.onDemand[p]; ok {
		content, _ := r.readBlob(p, blob)
		return content, true
	}
	content, ok := r.content[p]
	return content, ok
}

// readBlob reads a file the tree names by its blob, through the reader the options name now.
func (r *TreeRenderer) readBlob(p, blob string) ([]byte, error) {
	if r.opts.Read == nil {
		return nil, errors.New("no reader for blob " + blob)
	}
	return r.opts.Read(p, blob)
}

// ReadWith makes the renderer read the files its tree only names through read from now on.
func (r *TreeRenderer) ReadWith(read func(path, blob string) ([]byte, error)) { r.opts.Read = read }

// filesystem is an in-memory filesystem of the tree with replace layered over it, in which a file the
// tree only names is read when it is opened.
func (r *TreeRenderer) filesystem(fSys filesys.FileSystem, replace map[string][]byte) *onDemandFS {
	blobs := maps.Clone(r.onDemand)
	for p := range replace {
		delete(blobs, p)
	}
	return &onDemandFS{FileSystem: fSys, blobs: blobs, read: r.readBlob}
}

// onDemandFS is a filesystem in which some files are only named: the wrapped one holds an empty file
// for each, so that it exists, is listed and can be removed, and its content is read when it is
// opened. The content is not kept.
type onDemandFS struct {
	filesys.FileSystem

	// blobs maps the tree path of each file that is only named to its blob.
	blobs map[string]string
	read  func(path, blob string) ([]byte, error)
	// failure is the first read that failed since build was called.
	failure error
}

// build runs kustomize over dir of the filesystem seen through fSys, which is f or wraps it. Kustomize
// reports a base whose kustomization it cannot read as one that has none, or builds it from a second
// kustomization file beside it. So a read that failed fails the build, and the build's error carries it.
func (f *onDemandFS) build(fSys filesys.FileSystem, dir string) (resmap.ResMap, error) {
	f.failure = nil
	resMap, err := build(fSys, path.Join(renderMountPoint, dir))
	switch {
	case err == nil && f.failure == nil:
		return resMap, nil
	case err == nil:
		return nil, fmt.Errorf("kustomize build: %w", f.failure)
	case f.failure != nil && !strings.Contains(err.Error(), f.failure.Error()):
		return nil, fmt.Errorf("kustomize build: %w: %w", f.failure, err)
	}
	return nil, fmt.Errorf("kustomize build: %w", err)
}

// name makes the file at tree path p one that is read when it is opened.
func (f *onDemandFS) name(p, blob string) {
	if f.blobs == nil {
		f.blobs = map[string]string{}
	}
	f.blobs[p] = blob
}

// refuseUnreadRoot fails a build of dir whose own kustomization could not be read. A build rewrites
// its root's kustomization before kustomize opens it, so kustomize would not meet the failure.
func (f *onDemandFS) refuseUnreadRoot(dir string) error {
	for p := range f.blobs {
		if !isKustomizationFile(p) || slashDir(p) != dir {
			continue
		}
		_, err := f.ReadFile(path.Join(renderMountPoint, p))
		return err
	}
	return nil
}

// ReadFile reads a file that is only named through read. A kustomization is named only when it could
// not be read as the tree was, so what it declares was never checked (refuseBeforeBuild): it stays
// unread until an update gives its content, or a base that reads again could fetch over the network.
func (f *onDemandFS) ReadFile(p string) ([]byte, error) {
	r := rel(p)
	blob, named := f.blobs[r]
	if !named {
		return f.FileSystem.ReadFile(p)
	}
	content, err := f.read(r, blob)
	if err == nil && isKustomizationFile(r) {
		err = errors.New("it could not be read when the tree was")
	}
	if err != nil {
		err = fmt.Errorf("read %s: %w", r, err)
		if f.failure == nil {
			f.failure = err
		}
		return nil, err
	}
	return content, nil
}

func (f *onDemandFS) Open(p string) (filesys.File, error) {
	if _, named := f.blobs[rel(p)]; !named {
		return f.FileSystem.Open(p)
	}
	content, err := f.ReadFile(p)
	if err != nil {
		return nil, err
	}
	one := filesys.MakeFsInMemory()
	if err := one.WriteFile(p, content); err != nil {
		return nil, err
	}
	return one.Open(p)
}

// WriteFile gives a file content of its own, whatever blob it was named by.
func (f *onDemandFS) WriteFile(p string, content []byte) error {
	delete(f.blobs, rel(p))
	return f.FileSystem.WriteFile(p, content)
}

func (f *onDemandFS) RemoveAll(p string) error {
	delete(f.blobs, rel(p))
	return f.FileSystem.RemoveAll(p)
}
