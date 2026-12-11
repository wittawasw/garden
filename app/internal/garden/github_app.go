package garden

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"
)

type githubApp struct {
	id, installation, webhookSecret string
	key                             *rsa.PrivateKey
	api                             string
}

// ConfigureGitHubApp leaves the integration optional for existing installations.
func (w *Web) ConfigureGitHubApp(id, installation, keyFile, webhookSecret string) error {
	w.github.webhookSecret = webhookSecret
	if id == "" && installation == "" && keyFile == "" {
		return nil
	}
	for _, value := range []string{id, installation} {
		n, err := strconv.ParseUint(value, 10, 64)
		if err != nil || n == 0 {
			return errors.New("set numeric GitHub App and installation IDs")
		}
	}
	data, err := os.ReadFile(keyFile)
	if err != nil {
		return fmt.Errorf("read GitHub App private key: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return errors.New("invalid GitHub App private key PEM")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		parsed, e := x509.ParsePKCS8PrivateKey(block.Bytes)
		var ok bool
		key, ok = parsed.(*rsa.PrivateKey)
		if e != nil || !ok {
			return errors.New("GitHub App private key must be RSA")
		}
	}
	w.github = githubApp{id: id, installation: installation, webhookSecret: webhookSecret, key: key, api: "https://api.github.com"}
	return nil
}

func (a githubApp) token(ctx context.Context) (string, error) {
	if a.key == nil {
		return "", errors.New("Configure a GitHub App with Pull requests write access first.")
	}
	now := time.Now()
	claims, _ := json.Marshal(struct {
		Issuer  string `json:"iss"`
		Issued  int64  `json:"iat"`
		Expires int64  `json:"exp"`
	}{a.id, now.Add(-time.Minute).Unix(), now.Add(8 * time.Minute).Unix()})
	encode := base64.RawURLEncoding.EncodeToString
	unsigned := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(claims)
	digest := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	var grant struct{ Token string }
	err = a.request(ctx, http.MethodPost, "/app/installations/"+a.installation+"/access_tokens", unsigned+"."+encode(sig), nil, &grant)
	if err == nil && grant.Token == "" {
		err = errors.New("GitHub returned an empty installation token")
	}
	return grant.Token, err
}

func (a githubApp) request(ctx context.Context, method, path, token string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.api+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	payload := io.LimitReader(resp.Body, 8<<20)
	if resp.StatusCode/100 != 2 {
		var failure struct{ Message string }
		_ = json.NewDecoder(payload).Decode(&failure)
		return fmt.Errorf("GitHub returned HTTP %d. %s", resp.StatusCode, clip(failure.Message, 300))
	}
	return json.NewDecoder(payload).Decode(output)
}
