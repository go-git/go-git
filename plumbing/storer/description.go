package storer

// DescriptionStorer is a storage of the repository description, the free-form
// text Git keeps in the `description` file of the git directory and that tools
// such as gitweb display as the repository summary.
type DescriptionStorer interface {
	// Description returns the contents of the description file. It returns
	// an empty string and no error when the repository has no description.
	Description() (string, error)

	// SetDescription replaces the contents of the description file.
	SetDescription(description string) error
}
