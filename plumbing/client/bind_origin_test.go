package client

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	xhttp "github.com/go-git/go-git/v6/plumbing/transport/http"
)

type testAuth struct{}

func (testAuth) Authorizer(r *http.Request) error {
	r.Header.Set("Authorization", "Bearer fixture-token")
	return nil
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func credFor(t *testing.T, c *Client, repo, target string) *xhttp.Credential {
	t.Helper()
	fn := c.opts.http.Credentials
	if fn == nil {
		t.Fatal("no credentials composed")
	}
	cred, err := fn(context.Background(), &xhttp.CredentialRequest{
		RepositoryURL: mustURL(t, repo),
		TargetOrigin:  mustURL(t, target),
	})
	if err != nil {
		t.Fatal(err)
	}
	return cred
}

func TestBindHTTPAuthToOrigin(t *testing.T) {
	// Bound: cross-origin submodule target declines, same-origin supplies.
	c := New(WithHTTPAuth(testAuth{}), BindHTTPAuthToOrigin("https://a.example/repo.git"))
	if cred := credFor(t, c, "https://b.example/sub.git", "https://b.example"); cred != nil && cred.Authorizer != nil {
		t.Fatal("cross-origin target must decline the bound WithHTTPAuth credential")
	}
	if cred := credFor(t, c, "https://b.example/sub.git", "https://a.example"); cred == nil || cred.Authorizer == nil {
		t.Fatal("same-origin target must supply the bound WithHTTPAuth credential")
	}
	// Unbound: legacy behaviour — supplied for the handshake repository origin.
	c2 := New(WithHTTPAuth(testAuth{}))
	if cred := credFor(t, c2, "https://b.example/sub.git", "https://b.example"); cred == nil || cred.Authorizer == nil {
		t.Fatal("unbound WithHTTPAuth must keep ForRepositoryOrigin behaviour")
	}
	// Explicit credential sources are not bound.
	c3 := New(
		WithHTTPCredentials(func(_ context.Context, req *xhttp.CredentialRequest) (*xhttp.Credential, error) {
			return &xhttp.Credential{Authorizer: testAuth{}.Authorizer}, nil
		}),
		BindHTTPAuthToOrigin("https://a.example/repo.git"),
	)
	if cred := credFor(t, c3, "https://b.example/sub.git", "https://b.example"); cred == nil || cred.Authorizer == nil {
		t.Fatal("WithHTTPCredentials sources must be consulted exactly as supplied")
	}
}
