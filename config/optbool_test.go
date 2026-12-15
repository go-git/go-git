package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseConfigBool(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want OptBool
	}{
		// Truthy values, case-insensitive.
		{"true", OptBoolTrue},
		{"True", OptBoolTrue},
		{"TRUE", OptBoolTrue},
		{"yes", OptBoolTrue},
		{"Yes", OptBoolTrue},
		{"YES", OptBoolTrue},
		{"on", OptBoolTrue},
		{"On", OptBoolTrue},
		{"ON", OptBoolTrue},
		{"1", OptBoolTrue},

		// Falsy values, case-insensitive.
		{"false", OptBoolFalse},
		{"False", OptBoolFalse},
		{"FALSE", OptBoolFalse},
		{"no", OptBoolFalse},
		{"No", OptBoolFalse},
		{"NO", OptBoolFalse},
		{"off", OptBoolFalse},
		{"Off", OptBoolFalse},
		{"OFF", OptBoolFalse},
		{"0", OptBoolFalse},

		// Arbitrary integers, mirroring upstream's !!v on git_parse_int.
		{"2", OptBoolTrue},
		{"-1", OptBoolTrue},
		{"010", OptBoolTrue}, // strconv.Atoi parses decimal, not octal.
		{"99999", OptBoolTrue},
		{"-0", OptBoolFalse},
		{"0000", OptBoolFalse},
		{"+1", OptBoolTrue},

		// Anything else stays unset, including empty / unrecognised.
		{"", OptBoolUnset},
		{"maybe", OptBoolUnset},
		{"t", OptBoolUnset}, // strconv.ParseBool would accept this; Git does not.
		{"T", OptBoolUnset},
		{"f", OptBoolUnset},
		{"F", OptBoolUnset},
		{"0x1", OptBoolUnset},      // not decimal
		{"1.5", OptBoolUnset},      // not an integer
		{"  true  ", OptBoolUnset}, // trimming is the caller's job.
	}

	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			t.Parallel()
			got := parseConfigBool(tc.in)
			assert.Equal(t, tc.want, got, "parseConfigBool(%q)", tc.in)
		})
	}
}

func TestUnmarshalProtectNTFSAcceptsGitStyleBooleans(t *testing.T) {
	t.Parallel()

	tests := []struct {
		value string
		want  OptBool
	}{
		{"true", OptBoolTrue},
		{"yes", OptBoolTrue},
		{"on", OptBoolTrue},
		{"1", OptBoolTrue},
		{"false", OptBoolFalse},
		{"no", OptBoolFalse},
		{"off", OptBoolFalse},
		{"0", OptBoolFalse},
	}

	for _, tc := range tests {
		t.Run(tc.value, func(t *testing.T) {
			t.Parallel()

			body := []byte("[core]\n\tprotectNTFS = " + tc.value + "\n\tprotectHFS = " + tc.value +
				"\n\tignoreCase = " + tc.value + "\n\twarnAmbiguousRefs = " + tc.value + "\n")
			cfg := NewConfig()
			err := cfg.Unmarshal(body)
			assert.NoError(t, err)
			assert.Equal(t, tc.want, cfg.Core.ProtectNTFS, "protectNTFS")
			assert.Equal(t, tc.want, cfg.Core.ProtectHFS, "protectHFS")
			assert.Equal(t, tc.want, cfg.Core.IgnoreCase, "ignoreCase")
			assert.Equal(t, tc.want, cfg.Core.WarnAmbiguousRefs, "warnAmbiguousRefs")
		})
	}
}

func TestUnmarshalProtectNTFSUnsetForUnrecognised(t *testing.T) {
	t.Parallel()

	body := []byte("[core]\n\tprotectNTFS = maybe\n\tprotectHFS = maybe\n\tignoreCase = maybe\n\twarnAmbiguousRefs = maybe\n")
	cfg := NewConfig()
	err := cfg.Unmarshal(body)
	assert.NoError(t, err)
	assert.Equal(t, OptBoolUnset, cfg.Core.ProtectNTFS,
		"unrecognised value should leave protectNTFS unset")
	assert.Equal(t, OptBoolUnset, cfg.Core.ProtectHFS,
		"unrecognised value should leave protectHFS unset")
	assert.Equal(t, OptBoolUnset, cfg.Core.IgnoreCase,
		"unrecognised value should leave ignoreCase unset")
	assert.Equal(t, OptBoolUnset, cfg.Core.WarnAmbiguousRefs,
		"unrecognised value should leave warnAmbiguousRefs unset")
}

func TestMarshalIgnoreCaseOnlyWhenSet(t *testing.T) {
	t.Parallel()

	cfg := NewConfig()
	b, err := cfg.Marshal()
	assert.NoError(t, err)
	assert.NotContains(t, string(b), "ignoreCase")

	cfg.Core.IgnoreCase = NewOptBool(false)
	b, err = cfg.Marshal()
	assert.NoError(t, err)
	assert.Contains(t, string(b), "\tignoreCase = false\n")

	got := NewConfig()
	assert.NoError(t, got.Unmarshal(b))
	assert.Equal(t, OptBoolFalse, got.Core.IgnoreCase)
}

func TestMarshalWarnAmbiguousRefsOnlyWhenSet(t *testing.T) {
	t.Parallel()

	cfg := NewConfig()
	b, err := cfg.Marshal()
	assert.NoError(t, err)
	assert.NotContains(t, string(b), "warnAmbiguousRefs")

	cfg.Core.WarnAmbiguousRefs = NewOptBool(false)
	b, err = cfg.Marshal()
	assert.NoError(t, err)
	assert.Contains(t, string(b), "\twarnAmbiguousRefs = false\n")

	got := NewConfig()
	assert.NoError(t, got.Unmarshal(b))
	assert.Equal(t, OptBoolFalse, got.Core.WarnAmbiguousRefs)
}
