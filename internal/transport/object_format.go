package transport

import (
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/storage"
)

// ErrUnsupportedObjectFormat is returned by a push when the server does not
// support the local repository's object format. transport.
// ErrUnsupportedObjectFormat aliases this value.
var ErrUnsupportedObjectFormat = errors.New("the receiving end does not support this repository's hash algorithm")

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

// PushObjectFormat returns st's object format, reading the config once, and
// ErrUnsupportedObjectFormat when a receive-pack server that advertised caps
// cannot store objects in that format. A server that does not advertise
// object-format only speaks sha1, and an advertising server must list the
// format. `git push` to such a server prints "the receiving end does not
// support this repository's hash algorithm", also when there is nothing to
// push.
func PushObjectFormat(st storage.Storer, caps capability.List) (config.ObjectFormat, error) {
	format, err := ConfiguredObjectFormat(st)
	if err != nil {
		return config.UnsetObjectFormat, err
	}

	advertised := []string{config.SHA1.String()}
	if caps.Supports(capability.ObjectFormat) {
		advertised = caps.Get(capability.ObjectFormat)
	}
	if !slices.Contains(advertised, format.String()) {
		return config.UnsetObjectFormat, ErrUnsupportedObjectFormat
	}
	return format, nil
}
