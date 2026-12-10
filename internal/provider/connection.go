package provider

import (
	"errors"
	"strconv"

	"github.com/saschazesiger/CI-Plane/internal/secret"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// TokenName is the name of the secret with the token of a connection.
func TokenName(id int64) string { return "connection:" + strconv.FormatInt(id, 10) + ":token" }

// ErrNoToken says that the connection of a pool is gone, or that its token
// cannot be read.
var ErrNoToken = errors.New("the connection of the pool is missing: choose one, or enter its API token, on the Pools page")

// Token reads the token of a connection. ErrNoToken if there is none.
func Token(st *store.Store, box *secret.Box, id int64) (string, error) {
	var tok []byte
	err := st.View(func(tx *store.Tx) error {
		var err error
		tok, err = box.Get(tx, TokenName(id))
		return err
	})
	switch {
	case errors.Is(err, store.ErrNotFound) || err == nil && len(tok) == 0:
		return "", ErrNoToken
	case err != nil:
		return "", err
	}
	return string(tok), nil
}
