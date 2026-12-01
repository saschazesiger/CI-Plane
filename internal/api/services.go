// Package api serves the web interface and its JSON API.
package api

import (
	"github.com/saschazesiger/Z-Dash/server/cloudflare"

	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// The three services below are what the interface needs from the packages
// node, github and cloudflare. The demo mode has stand-ins for all of them.

// WorkerFacts is what a first connection to a host finds.
type WorkerFacts struct {
	HostKey     string `json:"hostKey"`     // authorized_keys format; pinned when the worker is added
	Fingerprint string `json:"fingerprint"` // SHA256:... of the host key, to show
	CPUs        int    `json:"cpus"`
	MemMB       int    `json:"memMb"`
	DiskMB      int    `json:"diskMb"`     // size of the filesystem Docker stores its data on
	DiskFreeMB  int    `json:"diskFreeMb"` // free on that filesystem
	Docker      string `json:"docker"`     // Docker version
	OS          string `json:"os"`         // e.g. "Ubuntu 24.04"
	Arch        string `json:"arch"`       // e.g. "x86_64"
}

// Workers manages the hosts that run runners.
type Workers interface {
	// PublicKey is the SSH public key of this installation.
	PublicKey() string
	// SetupCommand is the one line to paste on a new worker as root.
	SetupCommand() string
	// RemoveCommand is the one line that undoes SetupCommand.
	RemoveCommand() string
	// Check connects once to a host that is not stored yet. The error text
	// is shown to the user as it is and should say what to do.
	Check(ctx context.Context, host string, port int, user string) (WorkerFacts, error)
	// Prepare makes a stored worker ready for jobs: pulls the images, starts
	// the registry mirror, runs a test container. progress receives one
	// short line per step as it begins.
	Prepare(ctx context.Context, w model.Worker, progress func(step string)) error
	// Cleanup removes leftovers on a worker now and says what it freed.
	Cleanup(ctx context.Context, w model.Worker) (string, error)
	// Changed tells the service that workers were added, edited or removed
	// in the store, or that settings changed.
	Changed()
	// Status is the live view of a worker; it never blocks.
	Status(workerID int64) engine.WorkerStatus
}

// ManifestForm is the form the browser posts to GitHub to create an app.
type ManifestForm struct {
	Action   string `json:"action"`   // URL on github.com
	Manifest string `json:"manifest"` // JSON, sent as the form field "manifest"
	State    string `json:"state"`    // returned by GitHub, checked by Complete
}

// ErrInUse marks a refusal to remove something that is still in use; the
// text of the error says what to change first.
var ErrInUse = errors.New("in use")

// AccountHealth is the live view of a GitHub account.
type AccountHealth struct {
	LastWebhookAt int64  `json:"lastWebhookAt"` // Unix ms; 0 = none since start
	LastError     string `json:"lastError"`     // last API or webhook problem, empty if fine
	RateRemaining int    `json:"rateRemaining"` // API requests left this hour; -1 = unknown
}

// GitHub manages the GitHub Apps.
type GitHub interface {
	// Manifest prepares the creation of an app owned by the signed-in user
	// (org empty) or by an organisation. publicURL is where GitHub reaches
	// CI-Plane (the webhook is publicURL + "/webhook"); returnURL is where
	// the browser comes back to with ?code=...&state=...
	Manifest(org, publicURL, returnURL string) (ManifestForm, error)
	// RunnerManifest prepares the creation of the app of a runner account:
	// one that only starts the relay workflow of pools in repositories of
	// its owner, receives no jobs and registers no runners.
	RunnerManifest(org, returnURL string) (ManifestForm, error)
	// Complete finishes the creation with the code GitHub passed back and
	// stores the account.
	Complete(ctx context.Context, code, state string) (model.Account, error)
	// InstallURL is the page on GitHub where the app is installed on
	// repositories.
	InstallURL(a model.Account) string
	// Sync reads the installation and its repositories into the store.
	Sync(ctx context.Context, accountID int64) error
	// Remove forgets an account and returns the page on GitHub where the
	// app itself can be deleted.
	Remove(ctx context.Context, accountID int64) (settingsURL string, err error)
	// SetPublicURL points the webhooks of all apps to a new public URL.
	SetPublicURL(ctx context.Context, publicURL string) error
	// Health is the live view of an account; it never blocks.
	Health(accountID int64) AccountHealth
}

// TunnelStatus is the live view of the tunnel, as the Z-Dash server reports
// it (configured, publicUrl, connected, verified, error ...).
type TunnelStatus = cloudflare.Status

// Relay runs the runners of the pools on machines of GitHub and of other
// providers.
type Relay interface {
	// ServeHTTP hands runs of the relay workflow their runner
	// (/webhook/relay on the tunnel).
	http.Handler
	// Check says what keeps a pool from working whose runs the app of
	// accountID (0: any app that sees it) starts in repo (owner/name).
	Check(ctx context.Context, accountID int64, repo string) RelayCheck
	// Workflow is the relay workflow to add to the repository of a pool.
	Workflow() string
	// WriteFile writes a file of CI-Plane's (what names it in the commit)
	// into the default branch of a private repository, through the app of
	// accountID; replace says whether a different file there may be
	// replaced. Its error says what to do.
	WriteFile(ctx context.Context, accountID int64, repo, path, content, what string, replace func(old string) bool) error
}

// CircleCI runs the runners of the pools of kind model.PoolCircleCI on
// machines of CircleCI.
type CircleCI interface {
	// ServeHTTP hands jobs of pipelines on CircleCI their runner
	// (/webhook/circleci on the tunnel).
	http.Handler
	// Check says what keeps a pool from working.
	Check(ctx context.Context, pool model.Pool) RelayCheck
	// Lookup checks a token and reads the ids of the project with it; its
	// error says what to do.
	Lookup(ctx context.Context, project model.CircleCIPool, token string) (model.CircleCIPool, error)
	// Config is the .circleci/config.yml to add to the project of a pool.
	Config() string
	// Me checks a token and returns the person of CircleCI it belongs to,
	// with the organisations it sees (Login, Orgs); its error says what to
	// do.
	Me(ctx context.Context, token string) (CircleAccount, error)
	// Setup sets up a repository of GitHub (owner/name) as a project on
	// CircleCI, if it is not one yet, and returns it with its ids. Its
	// error says what to do.
	Setup(ctx context.Context, repo, token string) (model.CircleCIPool, error)
}

// CircleAccount is an account of CircleCI: the API token of a person of
// CircleCI, kept sealed as CircleCIAccountTokenName(ID), and the
// organisations on CircleCI it sees. Pools on CircleCI set up their
// projects and start their pipelines with one of them.
type CircleAccount struct {
	ID    int64    `json:"id"`
	Login string   `json:"login"`
	Orgs  []string `json:"orgs"` // slugs, like gh/acme
}

// circleAccountsKey keeps the accounts of CircleCI, without their tokens.
const circleAccountsKey = "circleci.accounts"

// The one account of CircleCI of earlier versions: its token and login.
const (
	oldCircleTokenName = "circleci:account:token"
	oldCircleLoginKey  = "circleci.account"
)

// CircleCIAccountTokenName is the name of the secret with the token of an
// account of CircleCI.
func CircleCIAccountTokenName(id int64) string {
	return "circleci:account:" + strconv.FormatInt(id, 10) + ":token"
}

// CircleAccounts reads the accounts of CircleCI, oldest first.
func CircleAccounts(tx *store.Tx) ([]CircleAccount, error) {
	b, err := tx.Get(circleAccountsKey)
	if errors.Is(err, store.ErrNotFound) {
		return []CircleAccount{}, nil
	}
	if err != nil {
		return nil, err
	}
	var out []CircleAccount
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// SaveCircleAccounts stores the accounts of CircleCI.
func SaveCircleAccounts(tx *store.Tx, list []CircleAccount) error {
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return tx.Set(circleAccountsKey, b)
}

// MigrateCircleAccounts turns the one account of CircleCI of earlier
// versions into the first of the list. A sealed secret does not depend on
// its name, so it moves as it is.
func MigrateCircleAccounts(tx *store.Tx) error {
	sealed, err := tx.Get("secret:" + oldCircleTokenName)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	list, err := CircleAccounts(tx)
	if err != nil {
		return err
	}
	login, _ := tx.Get(oldCircleLoginKey)
	id := int64(1)
	for _, a := range list {
		id = max(id, a.ID+1)
	}
	list = append(list, CircleAccount{ID: id, Login: string(login), Orgs: []string{}})
	if err := tx.Set("secret:"+CircleCIAccountTokenName(id), sealed); err != nil {
		return err
	}
	if err := SaveCircleAccounts(tx, list); err != nil {
		return err
	}
	if err := tx.Delete("secret:" + oldCircleTokenName); err != nil {
		return err
	}
	return tx.Delete(oldCircleLoginKey)
}

// CircleAccountFor picks the account of CircleCI for a project (slug
// gh/owner/name): the one chosen, if it is there; else the first that sees
// the project's organisation; else the first. false if there is none.
func CircleAccountFor(list []CircleAccount, chosen int64, project string) (CircleAccount, bool) {
	for _, a := range list {
		if chosen != 0 && a.ID == chosen {
			return a, true
		}
	}
	if chosen != 0 {
		return CircleAccount{}, false
	}
	org := project
	if i := strings.LastIndex(project, "/"); i > 0 {
		org = project[:i]
	}
	for _, a := range list {
		for _, o := range a.Orgs {
			if strings.EqualFold(o, org) {
				return a, true
			}
		}
	}
	if len(list) > 0 {
		return list[0], true
	}
	return CircleAccount{}, false
}

// FieldError is an error that belongs to one field of a form, by its JSON
// name.
type FieldError struct {
	Field   string
	Message string
}

func (e FieldError) Error() string { return e.Message }

// CircleCITokenName is the name of the secret that holds the API token of
// CircleCI of a pool.
func CircleCITokenName(poolID int64) string {
	return "circleci:pool:" + strconv.FormatInt(poolID, 10) + ":token"
}

// RelayCheck is what keeps a pool from working.
type RelayCheck struct {
	Problems []string `json:"problems"` // one sentence each; none if it is ready
	// AddURL opens GitHub's editor with the relay workflow filled in, when
	// it is missing from the repository.
	AddURL string `json:"addUrl,omitempty"`
}

// UsageTokenName is the name of the secret that holds the token of a
// person that reads the billing of a personal account, for the pools whose
// runs the app of accountID starts. GitHub lets no app read the billing of
// a personal account.
func UsageTokenName(accountID int64) string {
	return "github:" + strconv.FormatInt(accountID, 10) + ":usage-token"
}
