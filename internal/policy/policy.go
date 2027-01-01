// Package policy loads and evaluates YAML cleanup policies.
package policy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"
)

// Policy defines the retention rules for a registry repository.
type Policy struct {
	// KeepCount is the number of most-recent tagged images to retain for each
	// image name. Untagged images are counted separately.
	KeepCount int `yaml:"keep"`
	// MaxAge is the maximum age of images to retain (e.g. "30d", "720h").
	MaxAge string `yaml:"max_age"`
	// ProtectTags is a list of regex patterns; matching tags are never deleted.
	ProtectTags []string `yaml:"protect_tags"`
	// DeleteUntagged removes images with no tags once they are a day old.
	DeleteUntagged bool `yaml:"delete_untagged"`
	// DryRun forces dry-run mode regardless of CLI flag (policy-level override).
	// It is true unless the policy file sets it to false.
	DryRun bool `yaml:"dry_run"`

	// compiled regexes, populated by Validate.
	protectRegexps []*regexp.Regexp
	maxAgeDuration time.Duration
}

// Default returns a safe default policy.
func Default() *Policy {
	return &Policy{
		KeepCount:      10,
		MaxAge:         "30d",
		ProtectTags:    []string{`^v\d+\.\d+\.\d+$`},
		DeleteUntagged: true,
		DryRun:         true,
	}
}

// LoadFile reads and validates a YAML policy file. If path is empty the
// Default policy is returned.
func LoadFile(path string) (*Policy, error) {
	if path == "" {
		p := Default()
		if err := p.Validate(); err != nil {
			return nil, err
		}
		return p, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading policy file %q: %w", path, err)
	}

	// Reject unknown keys: a misspelled protect_tags or keep would otherwise be
	// ignored, and the images it was meant to keep would be deleted.
	p := Policy{DryRun: true}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&p); errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("policy file %q is empty", path)
	} else if err != nil {
		return nil, fmt.Errorf("parsing policy file %q: %w", path, err)
	}

	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("invalid policy %q: %w", path, err)
	}

	return &p, nil
}

// Validate compiles regexes and parses durations.
func (p *Policy) Validate() error {
	if p.KeepCount < 0 {
		return fmt.Errorf("keep must not be negative, got %d", p.KeepCount)
	}

	p.protectRegexps = nil
	for _, pat := range p.ProtectTags {
		re, err := regexp.Compile(pat)
		if err != nil {
			return fmt.Errorf("invalid protect_tags pattern %q: %w", pat, err)
		}
		p.protectRegexps = append(p.protectRegexps, re)
	}

	if p.MaxAge != "" {
		d, err := parseDuration(p.MaxAge)
		if err != nil {
			return fmt.Errorf("invalid max_age %q: %w", p.MaxAge, err)
		}
		if d <= 0 {
			return fmt.Errorf("max_age must be positive, got %q (leave it out to never delete by age)", p.MaxAge)
		}
		p.maxAgeDuration = d
	}

	return nil
}

// IsProtectedTag returns true if any tag matches a protect_tags pattern.
func (p *Policy) IsProtectedTag(tag string) bool {
	for _, re := range p.protectRegexps {
		if re.MatchString(tag) {
			return true
		}
	}
	return false
}

// MaxAgeDuration returns the parsed max_age as a time.Duration.
func (p *Policy) MaxAgeDuration() time.Duration {
	return p.maxAgeDuration
}

// parseDuration extends time.ParseDuration with day (d) support.
func parseDuration(s string) (time.Duration, error) {
	// handle Nd shorthand (e.g. "30d")
	if len(s) > 1 && s[len(s)-1] == 'd' {
		days, err := strconv.ParseFloat(s[:len(s)-1], 64)
		if err != nil {
			return 0, fmt.Errorf("cannot parse days from %q", s)
		}
		return time.Duration(days * 24 * float64(time.Hour)), nil
	}
	return time.ParseDuration(s)
}
