package garden

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const openCodeCredentialPrefix = "{garden-credential:"

var openCodeReference = regexp.MustCompile(`^(?:(?i:Bearer|Basic) )?\{(?:env:[A-Za-z_][A-Za-z0-9_]*|file:[^{}\r\n]+)\}$`)
var openCodeCredentialID = regexp.MustCompile(`^[0-9]+$`)

type configCredentialError string

func (e configCredentialError) Error() string { return string(e) }

func isOpenCodeCredentialField(key string) bool {
	key = strings.ReplaceAll(strings.ToLower(key), "-", "_")
	switch key {
	case "apikey", "api_key", "x_api_key", "authorization", "token", "access_token", "password", "clientsecret", "client_secret":
		return true
	}
	for _, suffix := range []string{"_api_key", "_token", "_password", "_client_secret"} {
		if strings.HasSuffix(key, suffix) {
			return true
		}
	}
	return false
}

func rewriteOpenCodeCredentials(value any, rewrite func(string) (string, error)) error {
	switch value := value.(type) {
	case map[string]any:
		for key, item := range value {
			if secret, ok := item.(string); ok && isOpenCodeCredentialField(key) && strings.TrimSpace(secret) != "" {
				replacement, err := rewrite(secret)
				if err != nil {
					return err
				}
				value[key] = replacement
				continue
			}
			if err := rewriteOpenCodeCredentials(item, rewrite); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range value {
			if err := rewriteOpenCodeCredentials(item, rewrite); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) openCodeConfigCredentialsDir() string {
	return filepath.Join(s.credentialsDir("opencode"), "config")
}

func (s *Store) resolveOpenCodeCredential(value string) (string, error) {
	id, managed := strings.CutPrefix(value, openCodeCredentialPrefix)
	if !managed {
		if openCodeReference.MatchString(strings.TrimSpace(value)) {
			return value, nil
		}
		return "", configCredentialError("The OpenCode configuration contains an unprotected credential. Save it again in AI Agents.")
	}
	id, closed := strings.CutSuffix(id, "}")
	if !closed || !openCodeCredentialID.MatchString(id) {
		return "", configCredentialError("The OpenCode configuration contains an invalid Garden credential reference.")
	}
	path := filepath.Join(s.openCodeConfigCredentialsDir(), id)
	if _, err := os.Stat(path); err != nil {
		return "", configCredentialError("A Garden credential referenced by OpenCode is missing. Replace it in the shared configuration.")
	}
	return "{file:" + path + "}", nil
}

func (s *Store) saveOpenCodeRuntime(runtime agentRuntime, config map[string]any) error {
	dir := s.openCodeConfigCredentialsDir()
	var staged []string
	saved := false
	defer func() {
		if !saved {
			for _, path := range staged {
				_ = os.Remove(path)
			}
		}
	}()
	err := rewriteOpenCodeCredentials(config, func(value string) (string, error) {
		if strings.HasPrefix(value, openCodeCredentialPrefix) {
			_, err := s.resolveOpenCodeCredential(value)
			return value, err
		}
		if openCodeReference.MatchString(strings.TrimSpace(value)) {
			return value, nil
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			return "", err
		}
		f, err := os.CreateTemp(dir, "")
		if err != nil {
			return "", err
		}
		staged = append(staged, f.Name())
		_, err = f.WriteString(value)
		if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
			return "", err
		}
		return openCodeCredentialPrefix + filepath.Base(f.Name()) + "}", nil
	})
	if err != nil {
		return err
	}
	if len(staged) > 0 {
		f, err := os.Open(dir)
		if err != nil {
			return err
		}
		if err = errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
		b, err := json.MarshalIndent(config, "", "  ")
		if err != nil {
			return err
		}
		if len(b) > 128<<10 {
			b, err = json.Marshal(config)
			if err != nil {
				return err
			}
			if len(b) > 128<<10 {
				return configCredentialError("The protected OpenCode configuration exceeds 128 KB.")
			}
		}
		runtime.Config = string(b)
	}
	if err := s.saveRuntime(runtime); err != nil {
		return err
	}
	saved = true
	return nil
}
