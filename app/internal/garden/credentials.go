package garden

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type credentialInfo struct {
	Provider, Endpoint, Header string
	Updated                    int64
}

type runtimeCredential struct {
	credentialInfo
	Secret string
}

func credentialEndpoint(value string) (*url.URL, error) {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, errors.New("Enter an HTTPS API base URL without a query, fragment, or credentials.")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u, nil
}

func (c runtimeCredential) authorize(req *http.Request) {
	req.Header.Del("Authorization")
	req.Header.Del("X-Api-Key")
	if c.Header == "x-api-key" {
		req.Header.Set("X-Api-Key", c.Secret)
		if req.Header.Get("Anthropic-Version") == "" {
			req.Header.Set("Anthropic-Version", "2023-06-01")
		}
	} else {
		req.Header.Set("Authorization", "Bearer "+c.Secret)
	}
}

func (c runtimeCredential) validate(ctx context.Context) error {
	target, err := credentialEndpoint(c.Endpoint)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.JoinPath("models").String(), nil)
	if err != nil {
		return errors.New("Could not build the credential test.")
	}
	c.authorize(req)
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("Could not reach the provider's models endpoint.")
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New("The provider rejected the models request. Check the key and API base URL.")
	}
	return nil
}

func (s *Store) credentialsDir(kind string) string {
	return filepath.Join(s.dir, "credentials", kind)
}

func (s *Store) credential(kind, provider string) (runtimeCredential, error) {
	var c runtimeCredential
	if (kind != "mcp" && (runtimeLabel(kind) == "" || !skillName.MatchString(provider))) ||
		(kind == "mcp" && !mcpConnectionName.MatchString(provider)) {
		return c, errors.New("Invalid credential provider.")
	}
	data, err := os.ReadFile(filepath.Join(s.credentialsDir(kind), provider+".json"))
	if err != nil {
		return c, err
	}
	var sealed sealedCredential
	if err = json.Unmarshal(data, &sealed); err != nil {
		return c, err
	}
	if len(sealed.Ciphertext) > 0 {
		box, e := s.credentialCipher(false)
		if e != nil {
			return c, e
		}
		if len(sealed.Nonce) != box.NonceSize() {
			return c, errors.New("invalid credential nonce")
		}
		data, err = box.Open(nil, sealed.Nonce, sealed.Ciphertext, []byte(kind+"/"+provider))
		if err != nil {
			return c, err
		}
	}
	err = json.Unmarshal(data, &c)
	return c, err
}

func (s *Store) credentialList(kind string) ([]credentialInfo, error) {
	files, err := os.ReadDir(s.credentialsDir(kind))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var result []credentialInfo
	for _, file := range files {
		provider, ok := strings.CutSuffix(file.Name(), ".json")
		if !ok || !skillName.MatchString(provider) || file.IsDir() {
			continue
		}
		c, err := s.credential(kind, provider)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		result = append(result, c.credentialInfo)
	}
	return result, nil
}

func (s *Store) saveCredential(kind string, c runtimeCredential) error {
	dir := s.credentialsDir(kind)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".credential-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	data, err := json.Marshal(c)
	if err != nil {
		f.Close()
		return err
	}
	sealed, err := s.sealCredential(kind, c.Provider, data)
	if err != nil {
		f.Close()
		return err
	}
	writeErr := json.NewEncoder(f).Encode(sealed)
	if err = errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, c.Provider+".json"))
}

func (c runtimeCredential) proxy() (string, func(), error) {
	target, err := credentialEndpoint(c.Endpoint)
	if err != nil {
		return "", nil, err
	}
	var random [24]byte
	if _, err = rand.Read(random[:]); err != nil {
		return "", nil, err
	}
	prefix := "/" + hex.EncodeToString(random[:])
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			req.Out.URL.Path = strings.TrimPrefix(req.Out.URL.Path, prefix)
			req.Out.URL.RawPath = ""
			req.SetURL(target)
			c.authorize(req.Out)
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "Provider connection failed", http.StatusBadGateway)
		},
	}
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, prefix+"/") {
				http.NotFound(w, r)
				return
			}
			proxy.ServeHTTP(w, r)
		}),
	}
	go func() { _ = server.Serve(listener) }()
	return "http://" + listener.Addr().String() + prefix, func() { _ = server.Close() }, nil
}
