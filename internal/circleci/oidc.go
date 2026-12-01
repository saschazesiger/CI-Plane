package circleci

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// claims are the claims of a CircleCI OIDC token that CI-Plane looks at.
// CircleCI's own claims carry the prefix oidc.circleci.com/.
type claims struct {
	Issuer    string          `json:"iss"`
	Subject   string          `json:"sub"`
	Audience  json.RawMessage `json:"aud"` // a string or a list
	Expires   int64           `json:"exp"`
	NotBefore int64           `json:"nbf"`
	IssuedAt  int64           `json:"iat"`
	OrgID     string          `json:"oidc.circleci.com/org-id"`
	ProjectID string          `json:"oidc.circleci.com/project-id"`
	// PipelineID is the pipeline in tokens of version 1 and 2; in version 3
	// it is the pipeline definition, and RunID the pipeline.
	PipelineID string          `json:"oidc.circleci.com/pipeline-id"`
	RunID      string          `json:"oidc.circleci.com/run-id"`
	WorkflowID string          `json:"oidc.circleci.com/workflow-id"`
	JobID      string          `json:"oidc.circleci.com/job-id"`
	SSHRerun   json.RawMessage `json:"oidc.circleci.com/ssh-rerun"`
	ContextIDs json.RawMessage `json:"oidc.circleci.com/context-ids"`
}

// contexts are the ids of the contexts the job runs with.
func (c claims) contexts() []string {
	var ids []string
	_ = json.Unmarshal(c.ContextIDs, &ids)
	return ids
}

// pipeline is the id of the pipeline the token's job belongs to.
func (c claims) pipeline() string {
	if c.RunID != "" {
		return c.RunID
	}
	return c.PipelineID
}

// sshRerun reports whether the job is a rerun with SSH, into which a person
// can log in.
func (c claims) sshRerun() bool {
	v := strings.Trim(strings.TrimSpace(string(c.SSHRerun)), `"`)
	return strings.EqualFold(v, "true")
}

func (c claims) hasAudience(want string) bool {
	var one string
	if json.Unmarshal(c.Audience, &one) == nil {
		return one == want
	}
	var many []string
	if json.Unmarshal(c.Audience, &many) == nil {
		for _, a := range many {
			if a == want {
				return true
			}
		}
	}
	return false
}

// errToken is a token that is not valid; its text goes back to the caller.
type errToken struct{ msg string }

func (e errToken) Error() string { return e.msg }

// peek reads the claims of a token without checking it, to know which
// issuer's keys to check it with.
func peek(token string) (claims, error) {
	var c claims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errToken{"the token is not a JWT"}
	}
	if err := decodeSegment(parts[1], &c); err != nil {
		return c, errToken{"the token's claims are not readable"}
	}
	return c, nil
}

// verifier checks tokens of CircleCI's issuers, one per organisation,
// against the keys each publishes.
type verifier struct {
	// base is where CircleCI's issuers are, https://oidc.circleci.com: the
	// issuer of an organisation is base/org/<organization id>.
	base string
	http *http.Client
	now  func() time.Time

	mu   sync.Mutex
	sets map[string]*keySet // by issuer
}

type keySet struct {
	keys    map[string]crypto.PublicKey // by key id
	fetched time.Time
}

func newVerifier(base string, client *http.Client, now func() time.Time) *verifier {
	return &verifier{base: strings.TrimRight(base, "/"), http: client, now: now, sets: map[string]*keySet{}}
}

// issuer is the issuer of the tokens of an organisation.
func (v *verifier) issuer(orgID string) string { return v.base + "/org/" + orgID }

// verify checks the signature, issuer, audience and times of a token of the
// organisation orgID and returns its claims.
func (v *verifier) verify(ctx context.Context, token, orgID, audience string) (claims, error) {
	var c claims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errToken{"the token is not a JWT"}
	}
	var head struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeSegment(parts[0], &head); err != nil {
		return c, errToken{"the token's header is not readable"}
	}
	if head.Alg != "RS256" && head.Alg != "ES256" {
		return c, errToken{"the token is not signed with RS256 or ES256"}
	}
	iss := v.issuer(orgID)
	key, err := v.key(ctx, iss, head.Kid)
	if err != nil {
		return c, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return c, errToken{"the token's signature is not readable"}
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	ok := false
	switch k := key.(type) {
	case *rsa.PublicKey:
		ok = head.Alg == "RS256" && rsa.VerifyPKCS1v15(k, crypto.SHA256, sum[:], sig) == nil
	case *ecdsa.PublicKey:
		if head.Alg == "ES256" && len(sig) == 64 {
			r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
			ok = ecdsa.Verify(k, sum[:], r, s)
		}
	}
	if !ok {
		return c, errToken{"the token's signature is wrong"}
	}
	if err := decodeSegment(parts[1], &c); err != nil {
		return c, errToken{"the token's claims are not readable"}
	}
	now := v.now().Unix()
	const skew = 60
	switch {
	case c.Issuer != iss:
		return c, errToken{"the token was not issued for the organisation of this project on CircleCI"}
	case !c.hasAudience(audience):
		return c, errToken{"the token is meant for someone else (audience)"}
	case c.Expires == 0 || now > c.Expires+skew:
		return c, errToken{"the token has expired"}
	case c.NotBefore > now+skew || c.IssuedAt > now+skew:
		return c, errToken{"the token is not valid yet"}
	}
	return c, nil
}

func decodeSegment(seg string, out any) error {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// key returns the public key with that id of an issuer, fetching its keys
// when it does not know it. CircleCI rotates them now and then.
func (v *verifier) key(ctx context.Context, iss, kid string) (crypto.PublicKey, error) {
	v.mu.Lock()
	set := v.sets[iss]
	var k crypto.PublicKey
	ok, fresh, stale := false, false, true
	if set != nil {
		k, ok = set.keys[kid]
		fresh = v.now().Sub(set.fetched) < time.Minute
		stale = v.now().Sub(set.fetched) > 6*time.Hour
	}
	v.mu.Unlock()
	if ok && !stale {
		return k, nil
	}
	if !ok && fresh {
		return nil, errToken{"the token was signed with a key CircleCI does not publish"}
	}
	keys, err := v.fetch(ctx, iss)
	if err != nil {
		if ok {
			return k, nil // keep using what was there
		}
		return nil, err
	}
	v.mu.Lock()
	v.sets[iss] = &keySet{keys: keys, fetched: v.now()}
	v.mu.Unlock()
	if k, ok = keys[kid]; !ok {
		return nil, errToken{"the token was signed with a key CircleCI does not publish"}
	}
	return k, nil
}

func (v *verifier) getJSON(ctx context.Context, addr string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "CI-Plane")
	resp, err := v.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return json.Unmarshal(b, out)
}

// fetch reads the keys of an issuer through its discovery document. The
// keys must come from the host of the issuer.
func (v *verifier) fetch(ctx context.Context, iss string) (map[string]crypto.PublicKey, error) {
	var disc struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := v.getJSON(ctx, iss+"/.well-known/openid-configuration", &disc); err != nil {
		return nil, fmt.Errorf("cannot read CircleCI's OIDC configuration: %w", err)
	}
	ju, err1 := url.Parse(disc.JWKSURI)
	bu, err2 := url.Parse(v.base)
	if err1 != nil || err2 != nil || ju.Scheme != bu.Scheme || ju.Host != bu.Host {
		return nil, fmt.Errorf("CircleCI's OIDC configuration names keys at %q, not on %s", disc.JWKSURI, bu.Host)
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
			Crv string `json:"crv"`
			X   string `json:"x"`
			Y   string `json:"y"`
		} `json:"keys"`
	}
	if err := v.getJSON(ctx, disc.JWKSURI, &set); err != nil {
		return nil, fmt.Errorf("cannot fetch the keys of CircleCI: %w", err)
	}
	out := map[string]crypto.PublicKey{}
	for _, k := range set.Keys {
		switch k.Kty {
		case "RSA":
			n, err1 := base64.RawURLEncoding.DecodeString(k.N)
			e, err2 := base64.RawURLEncoding.DecodeString(k.E)
			if err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
				continue
			}
			out[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		case "EC":
			x, err1 := base64.RawURLEncoding.DecodeString(k.X)
			y, err2 := base64.RawURLEncoding.DecodeString(k.Y)
			if k.Crv != "P-256" || err1 != nil || err2 != nil {
				continue
			}
			pk := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
			if !pk.Curve.IsOnCurve(pk.X, pk.Y) {
				continue
			}
			out[k.Kid] = pk
		}
	}
	if len(out) == 0 {
		return nil, errors.New("CircleCI publishes no keys CI-Plane can use")
	}
	return out, nil
}
