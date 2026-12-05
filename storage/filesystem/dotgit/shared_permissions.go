package dotgit

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/go-git/go-billy/v6"

	"github.com/go-git/go-git/v6/config"
)

// readSharedLooseObjectMode reads an explicit octal core.sharedRepository
// mode. Symbolic settings derive parts of their mode from the process umask;
// leave those and non-POSIX backends on the existing loose-object path.
func readSharedLooseObjectMode(fs billy.Filesystem) os.FileMode {
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" {
		return 0
	}
	if _, ok := fs.(billy.Chmod); !ok {
		return 0
	}
	f, err := fs.Open(configPath)
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()

	cfg, err := config.ReadConfig(f)
	if err != nil {
		return 0
	}
	raw := cfg.Raw.Section("core").Option("sharedRepository")
	if !strings.HasPrefix(raw, "0") {
		return 0
	}
	mode, err := strconv.ParseUint(raw, 8, 12)
	if err != nil || mode&0o600 != 0o600 {
		return 0
	}
	// Git ignores executable and special bits in the configured file mode.
	return os.FileMode(mode) & 0o666
}

// prepareSharedLooseObject applies the file mode before publishing the object.
// An explicit mode overrides the umask, but Git never makes loose objects
// writable. New fanout directories need search permission for readers and
// setgid for repositories granting group access.
func prepareSharedLooseObject(fs billy.Filesystem, temporaryPath, fanoutPath string, mode os.FileMode) error {
	chmod := fs.(billy.Chmod)
	if _, err := fs.Lstat(fanoutPath); errors.Is(err, os.ErrNotExist) {
		if err := fs.MkdirAll(fanoutPath, 0o700); err != nil {
			return fmt.Errorf("create shared loose-object directory: %w", err)
		}
		dirMode := mode | (mode&0o444)>>2
		if mode&0o060 != 0 {
			dirMode |= os.ModeSetgid
		}
		if err := chmod.Chmod(fanoutPath, dirMode); err != nil {
			return fmt.Errorf("set shared loose-object directory mode: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("stat shared loose-object directory: %w", err)
	}
	if err := chmod.Chmod(temporaryPath, mode&0o444); err != nil {
		return fmt.Errorf("set shared loose-object mode: %w", err)
	}
	return nil
}
