// Package config reads the standard B2_* settings from the environment, with a
// gitignored .env file filling in anything the environment leaves unset.
// Errors name the missing or invalid keys and never echo their values.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// ErrConfig marks missing or invalid configuration.
var ErrConfig = errors.New("config error")

// Config holds the B2 settings this sample uses. B2_PUBLIC_URL_BASE is not
// needed: the service never builds public object URLs.
type Config struct {
	KeyID  string
	Key    string
	Bucket string
	// Region is checked for format and printed at startup; Blazer discovers
	// the API endpoint from the key itself.
	Region string
}

var regionRE = regexp.MustCompile(`^[a-z]{2}-[a-z]+-[0-9]{3}$`)

// Load reads B2_APPLICATION_KEY_ID, B2_APPLICATION_KEY, B2_BUCKET_NAME and
// B2_REGION through getenv.
func Load(getenv func(string) string) (Config, error) {
	c := Config{
		KeyID:  strings.TrimSpace(getenv("B2_APPLICATION_KEY_ID")),
		Key:    strings.TrimSpace(getenv("B2_APPLICATION_KEY")),
		Bucket: strings.TrimSpace(getenv("B2_BUCKET_NAME")),
		Region: strings.TrimSpace(getenv("B2_REGION")),
	}
	var missing []string
	for _, kv := range [][2]string{
		{"B2_APPLICATION_KEY_ID", c.KeyID}, {"B2_APPLICATION_KEY", c.Key},
		{"B2_BUCKET_NAME", c.Bucket}, {"B2_REGION", c.Region},
	} {
		if kv[1] == "" {
			missing = append(missing, kv[0])
		}
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("%w: missing %s (set them in the environment or in .env; see .env.example)",
			ErrConfig, strings.Join(missing, ", "))
	}
	if !regionRE.MatchString(c.Region) {
		return Config{}, fmt.Errorf("%w: B2_REGION must look like <area>-<direction>-<number>, the region in your bucket's S3 endpoint", ErrConfig)
	}
	return c, nil
}

// ReadDotEnv parses KEY=VALUE lines. A missing file returns no values.
func ReadDotEnv(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read %s", ErrConfig, path)
	}
	defer f.Close()
	vals := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		vals[strings.TrimSpace(k)] = v
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%w: cannot parse %s", ErrConfig, path)
	}
	return vals, nil
}

// Layered returns a getenv that prefers the environment and falls back to file values.
func Layered(getenv func(string) string, file map[string]string) func(string) string {
	return func(k string) string {
		if v := getenv(k); v != "" {
			return v
		}
		return file[k]
	}
}
