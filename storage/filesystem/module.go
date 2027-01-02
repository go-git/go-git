package filesystem

import (
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem/dotgit"
)

// ModuleStorage implements storage for git submodules.
type ModuleStorage struct {
	dir *dotgit.DotGit
}

// Module returns the storage for the named submodule.
func (s *ModuleStorage) Module(name string) (storage.Storer, error) {
	fs, err := s.dir.Module(name)
	if err != nil {
		return nil, err
	}

	// Submodules carry their own object format independently of the
	// superproject. Existing modules read it from their own config;
	// uninitialized modules negotiate it during the initial fetch.
	return NewStorageWithOptions(fs, cache.NewObjectLRUDefault(), Options{}), nil
}
