package flags

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// ErrInvalidConfig is returned when an import document is malformed or
// describes an invalid set of flags. Nothing is applied in that case.
var ErrInvalidConfig = errors.New("invalid flag configuration")

// ConfigVersion is the only document version understood by Import.
const ConfigVersion = 1

// Format is a serialisation format for flag configuration documents.
type Format string

const (
	FormatJSON Format = "json"
	FormatYAML Format = "yaml"
)

// ParseFormat maps "json"/"yaml"/"yml" (case-insensitive; empty = JSON) to a Format.
func ParseFormat(s string) (Format, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "json":
		return FormatJSON, nil
	case "yaml", "yml":
		return FormatYAML, nil
	}
	return "", fmt.Errorf("%w: unknown format %q (use json or yaml)", ErrInvalidConfig, s)
}

// Config is the portable description of one environment's flags.
type Config struct {
	Version int          `json:"version" yaml:"version"`
	Flags   []FlagConfig `json:"flags" yaml:"flags"`
}

// FlagConfig is one flag in a Config. A nil Rollout means 100.
type FlagConfig struct {
	Key      string       `json:"key" yaml:"key"`
	Enabled  bool         `json:"enabled" yaml:"enabled"`
	Rollout  *int         `json:"rollout,omitempty" yaml:"rollout,omitempty"`
	Rules    []RuleConfig `json:"rules,omitempty" yaml:"rules,omitempty"`
	Requires []string     `json:"requires,omitempty" yaml:"requires,omitempty"`
}

// RuleConfig is a targeting rule in a Config.
type RuleConfig struct {
	Attribute string   `json:"attribute" yaml:"attribute"`
	Operator  Operator `json:"operator" yaml:"operator"`
	Values    []string `json:"values" yaml:"values"`
}

// Export snapshots every flag in st, sorted by key.
func Export(st FlagStore) Config {
	fl := st.List()
	sort.Slice(fl, func(i, j int) bool { return fl[i].Key < fl[j].Key })
	cfg := Config{Version: ConfigVersion, Flags: make([]FlagConfig, 0, len(fl))}
	for _, f := range fl {
		r := f.Rollout
		fc := FlagConfig{Key: f.Key, Enabled: f.Enabled, Rollout: &r}
		for _, rule := range f.Rules {
			fc.Rules = append(fc.Rules, RuleConfig{rule.Attribute, rule.Operator, append([]string{}, rule.Values...)})
		}
		fc.Requires = append(fc.Requires, f.Requires...)
		cfg.Flags = append(cfg.Flags, fc)
	}
	return cfg
}

// Encode writes cfg to w in the given format.
func (c Config) Encode(w io.Writer, f Format) error {
	switch f {
	case FormatYAML:
		enc := yaml.NewEncoder(w)
		enc.SetIndent(2)
		if err := enc.Encode(c); err != nil {
			return err
		}
		return enc.Close()
	default:
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(c)
	}
}

// DecodeConfig parses a configuration document. Unknown fields are rejected so
// typos don't silently drop settings.
func DecodeConfig(r io.Reader, f Format) (Config, error) {
	var c Config
	switch f {
	case FormatYAML:
		dec := yaml.NewDecoder(r)
		dec.KnownFields(true)
		if err := dec.Decode(&c); err != nil {
			if errors.Is(err, io.EOF) {
				return c, fmt.Errorf("%w: empty document", ErrInvalidConfig)
			}
			return c, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
	default:
		dec := json.NewDecoder(r)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			return c, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
		if dec.More() {
			return c, fmt.Errorf("%w: trailing data after document", ErrInvalidConfig)
		}
	}
	return c, nil
}

// ImportMode controls what happens to flags that already exist.
type ImportMode string

const (
	// ModeUpsert creates missing flags and overwrites existing ones with the
	// document's definition (the document is authoritative per flag).
	ModeUpsert ImportMode = "upsert"
	// ModeCreateOnly creates missing flags and leaves existing ones untouched.
	ModeCreateOnly ImportMode = "create_only"
)

// ImportOptions tunes Import. The zero value is ModeUpsert, applied for real.
type ImportOptions struct {
	Mode   ImportMode
	DryRun bool // validate and report, but change nothing
}

// ImportResult lists the flag keys affected by an import, each sorted.
type ImportResult struct {
	Created []string `json:"created"`
	Updated []string `json:"updated"`
	Skipped []string `json:"skipped"`
	DryRun  bool     `json:"dry_run"`
}

// Import applies cfg to st. The whole document is validated first (versions,
// keys, rollouts, rules, and the dependency graph as it will look afterwards),
// so an invalid document changes nothing. Flags not mentioned are left alone.
func Import(st FlagStore, cfg Config, opts ImportOptions) (ImportResult, error) {
	res := ImportResult{Created: []string{}, Updated: []string{}, Skipped: []string{}, DryRun: opts.DryRun}
	switch opts.Mode {
	case "", ModeUpsert, ModeCreateOnly:
	default:
		return res, fmt.Errorf("%w: unknown mode %q", ErrInvalidConfig, opts.Mode)
	}
	if cfg.Version != ConfigVersion {
		return res, fmt.Errorf("%w: unsupported version %d (want %d)", ErrInvalidConfig, cfg.Version, ConfigVersion)
	}

	// Project the post-import state so dependency checks see the final graph.
	final := map[string]Flag{}
	for _, f := range st.List() {
		final[f.Key] = f
	}
	existing := make(map[string]bool, len(final))
	for k := range final {
		existing[k] = true
	}

	seen := map[string]bool{}
	var apply []FlagConfig
	for i, fc := range cfg.Flags {
		if fc.Key == "" {
			return res, fmt.Errorf("%w: flag #%d has no key", ErrInvalidConfig, i+1)
		}
		if seen[fc.Key] {
			return res, fmt.Errorf("%w: duplicate flag %q", ErrInvalidConfig, fc.Key)
		}
		seen[fc.Key] = true
		if fc.Rollout != nil && (*fc.Rollout < 0 || *fc.Rollout > 100) {
			return res, fmt.Errorf("flag %q: %w", fc.Key, ErrInvalidPercentage)
		}
		for _, r := range fc.Rules {
			if err := (Rule{Attribute: r.Attribute, Operator: r.Operator, Values: r.Values}).validate(); err != nil {
				return res, fmt.Errorf("flag %q: %w", fc.Key, err)
			}
		}
		if existing[fc.Key] && opts.Mode == ModeCreateOnly {
			res.Skipped = append(res.Skipped, fc.Key)
			continue
		}
		rollout := 100
		if fc.Rollout != nil {
			rollout = *fc.Rollout
		}
		f := Flag{Key: fc.Key, Enabled: fc.Enabled, Rollout: rollout, Requires: append([]string(nil), fc.Requires...)}
		for _, r := range fc.Rules {
			f.Rules = append(f.Rules, Rule{r.Attribute, r.Operator, append([]string(nil), r.Values...)})
		}
		final[fc.Key] = f
		apply = append(apply, fc)
		if existing[fc.Key] {
			res.Updated = append(res.Updated, fc.Key)
		} else {
			res.Created = append(res.Created, fc.Key)
		}
	}
	get := func(key string) (Flag, error) {
		if f, ok := final[key]; ok {
			return f, nil
		}
		return Flag{}, ErrNotFound
	}
	for _, fc := range apply {
		if err := validateRequires(get, fc.Key, fc.Requires); err != nil {
			return res, fmt.Errorf("flag %q: %w", fc.Key, err)
		}
	}
	sort.Strings(res.Created)
	sort.Strings(res.Updated)
	sort.Strings(res.Skipped)
	if opts.DryRun {
		return res, nil
	}

	// Pass 1: create/update everything without dependencies, clearing old
	// prerequisites so no stale edge can look like a cycle in pass 2.
	for _, fc := range apply {
		f := final[fc.Key]
		if existing[fc.Key] {
			if err := st.SetRequires(fc.Key, nil); err != nil {
				return res, err
			}
			if err := st.Set(fc.Key, f.Enabled); err != nil {
				return res, err
			}
			if err := st.ClearRules(fc.Key); err != nil {
				return res, err
			}
		} else if err := st.Create(fc.Key, f.Enabled); err != nil {
			return res, err
		}
		if err := st.SetRollout(fc.Key, f.Rollout); err != nil {
			return res, err
		}
		for _, r := range f.Rules {
			if err := st.AddRule(fc.Key, r); err != nil {
				return res, err
			}
		}
	}
	// Pass 2: all flags exist and the final graph is acyclic, so any order works.
	for _, fc := range apply {
		if len(fc.Requires) == 0 {
			continue
		}
		if err := st.SetRequires(fc.Key, fc.Requires); err != nil {
			return res, err
		}
	}
	return res, nil
}
