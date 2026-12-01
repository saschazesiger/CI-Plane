// Package api serves the web interface and its JSON API.
package api

import (
	"github.com/saschazesiger/Z-Dash/server/cloudflare"

	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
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
	// Me checks a token and returns the login it belongs to; its error
	// says what to do.
	Me(ctx context.Context, token string) (string, error)
	// Setup sets up a repository of GitHub (owner/name) as a project on
	// CircleCI, if it is not one yet, and returns it with its ids. Its
	// error says what to do.
	Setup(ctx context.Context, repo, token string) (model.CircleCIPool, error)
}

// CircleCIAccountName is the name of the secret that holds the API token of
// CircleCI that the pools on CircleCI use unless they have one of their own.
const CircleCIAccountName = "circleci:account:token"

// CircleCIAccountKey is the key of the login that token belongs to.
const CircleCIAccountKey = "circleci.account"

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
