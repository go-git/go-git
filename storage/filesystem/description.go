package filesystem

import (
	"io"

	"github.com/go-git/go-git/v6/storage/filesystem/dotgit"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

// DescriptionStorage implements storer.DescriptionStorer backed by the
// `description` file in the git directory.
type DescriptionStorage struct {
	dir *dotgit.DotGit
}

// Description returns the contents of the description file, or an empty
// string if the file does not exist.
func (s *DescriptionStorage) Description() (desc string, err error) {
	f, err := s.dir.Description()
	if f == nil || err != nil {
		return "", err
	}

	defer ioutil.CheckClose(f, &err)
	b, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}

	return string(b), nil
}

// SetDescription writes the given contents to the description file,
// replacing any existing description.
func (s *DescriptionStorage) SetDescription(desc string) (err error) {
	f, err := s.dir.DescriptionWriter()
	if err != nil {
		return err
	}

	defer ioutil.CheckClose(f, &err)
	_, err = io.WriteString(f, desc)
	return err
}
