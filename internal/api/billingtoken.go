package api

import (
	"crypto/subtle"
	"fmt"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// The billing of an organisation on GitHub is read with the app of its
// account for runners. GitHub lets no app read that of a personal account,
// nor the budgets of an enterprise: a pool whose provider says so
// (provider.About.BillingToken) takes a token of the person for them. It is
// kept with the account for runners.

func (s *Server) hasUsageToken(tx *store.Tx, accountID int64) bool {
	if s.d.Box == nil || accountID == 0 {
		return false
	}
	b, err := s.d.Box.Get(tx, UsageTokenName(accountID))
	return err == nil && len(b) > 0
}

// needsToken reports whether the billing of a pool is read with a token of
// a person.
func needsToken(a model.Account, p model.Pool) bool {
	return !a.IsOrg() || p.Config[provider.FieldEnterprise] != ""
}

// usageToken checks the token of a person entered in a pool ("" if none
// was). It returns the one to keep, "" if there is nothing to keep, or what
// is wrong.
func (s *Server) usageToken(tx *store.Tx, p model.Pool, token string) (keep, wrong string, err error) {
	a, known := poolAccount(tx, p.AccountID)
	if !known || !s.d.Providers.About(p.Kind).BillingToken || !needsToken(a, p) {
		return "", "", nil
	}
	switch {
	case token == "" && (s.hasUsageToken(tx, a.ID) || a.IsOrg() && !p.UsesBilling()):
	case token == "" && a.IsOrg():
		return "", fmt.Sprintf("Enter a classic token of an owner or billing manager of the enterprise %s with the scope manage_billing:enterprise. GitHub shows the budgets of an enterprise to a person only.", p.Config[provider.FieldEnterprise]), nil
	case token == "" && p.UsesBilling():
		return "", fmt.Sprintf("Enter a token of %s with the permission Plan: read-only. GitHub lets no app read the billing of a personal account.", p.Owner()), nil
	case token == "":
		// A budget of minutes needs no token; with one, the pool shows
		// GitHub's numbers too.
	case !looksLikeToken(token):
		return "", "This does not look like a token of GitHub. Copy it again from GitHub, like github_pat_... or ghp_...", nil
	case s.d.Box == nil:
		return "", "This mode cannot keep tokens.", nil
	default:
		other, err := s.usageTokenOf(tx, token, a.ID)
		if err != nil {
			return "", "", err
		}
		if other != "" {
			return "", fmt.Sprintf("This is the token that reads the billing of %s. Enter the one of this pool's account; "+
				"if your browser filled it in, clear the field and leave it empty to keep the stored one.", other), nil
		}
	}
	return token, "", nil
}

// usageTokenOf names the other account whose stored billing token is that
// token, "" if none: a browser fills a saved password into any password
// field, and the token of one account read with another's is no good.
func (s *Server) usageTokenOf(tx *store.Tx, token string, accountID int64) (string, error) {
	if s.d.Box == nil {
		return "", nil
	}
	runners, err := tx.RunnerAccounts()
	if err != nil {
		return "", err
	}
	accs, err := tx.Accounts()
	if err != nil {
		return "", err
	}
	for _, a := range append(runners, accs...) {
		if a.ID == accountID {
			continue
		}
		if b, err := s.d.Box.Get(tx, UsageTokenName(a.ID)); err == nil && subtle.ConstantTimeCompare(b, []byte(token)) == 1 {
			return a.Owner, nil
		}
	}
	return "", nil
}
