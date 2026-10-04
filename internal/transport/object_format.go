package transport

import (
	"fmt"
	"reflect"

	"github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/storage"
)

// ConfiguredObjectFormat returns the repository's configured object format,
// defaulting to the package default when the storer is nil or its config is
// missing or unset. A typed nil storer, such as a nil *memory.Storage, counts
// as nil: SendPack ignored its storer before it checked the object format, and
// callers may still pass one. An error reading the config is returned.
func ConfiguredObjectFormat(st storage.Storer) (config.ObjectFormat, error) {
	if st == nil {
		return config.DefaultObjectFormat, nil
	}
	if v := reflect.ValueOf(st); v.Kind() == reflect.Pointer && v.IsNil() {
		return config.DefaultObjectFormat, nil
	}
	cfg, err := st.Config()
	if err != nil {
		return config.UnsetObjectFormat, fmt.Errorf("reading object format: %w", err)
	}
	if cfg == nil || cfg.Extensions.ObjectFormat == config.UnsetObjectFormat {
		return config.DefaultObjectFormat, nil
	}
	return cfg.Extensions.ObjectFormat, nil
}

// ObjectFormat is ConfiguredObjectFormat for callers that treat a config they
// cannot read as the default.
func ObjectFormat(st storage.Storer) config.ObjectFormat {
	format, err := ConfiguredObjectFormat(st)
	if err != nil {
		return config.DefaultObjectFormat
	}
	return format
}
