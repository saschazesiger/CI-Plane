package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// A connection is an API token of the person at a provider (see
// model.Connection). It is entered here, or in the form of a pool, which is
// the same: connect asks the provider whose it is, and keepConnection stores
// it. The token itself never leaves the server again.

// connectionView is a connection with the names of the pools that use it.
type connectionView struct {
	model.Connection
	Pools []string `json:"pools"`
}

func connectionViews(tx *store.Tx) ([]connectionView, error) {
	list, err := tx.Connections()
	if err != nil {
		return nil, err
	}
	out := []connectionView{}
	for _, c := range list {
		pools, err := poolsWith(tx, c.ID)
		if err != nil {
			return nil, err
		}
		v := connectionView{Connection: c, Pools: []string{}}
		for _, p := range pools {
			v.Pools = append(v.Pools, p.Name)
		}
		out = append(out, v)
	}
	return out, nil
}

// poolsWith are the pools that use a connection.
func poolsWith(tx *store.Tx, id int64) ([]model.Pool, error) {
	pools, err := tx.Pools()
	out := []model.Pool{}
	for _, p := range pools {
		if p.ConnectionID == id {
			out = append(out, p)
		}
	}
	return out, err
}

// looksLikeToken keeps out what cannot be a token, like half of one.
func looksLikeToken(s string) bool {
	return len(s) >= 20 && len(s) <= 400 && !strings.ContainsAny(s, " \t\r\n")
}

// sentence makes a message of a provider one for the interface.
func sentence(s string) string {
	if s = strings.TrimRight(s, "."); s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:] + "."
}

// connect asks a provider whose token that is. What is wrong with it is a
// provider.FieldError of provider.FieldToken.
func (s *Server) connect(ctx context.Context, kind, token string) (model.Connection, error) {
	bad := func(msg string) (model.Connection, error) {
		return model.Connection{}, provider.FieldError{Field: provider.FieldToken, Message: msg}
	}
	a := s.d.Providers.About(kind)
	c, ok := s.d.Providers.Of(kind).(provider.Connector)
	switch {
	case !ok || a.Connection == nil:
		return bad("This provider takes no token")
	case s.d.Box == nil:
		return bad("This mode cannot keep tokens")
	case !looksLikeToken(token):
		return bad("This does not look like the " + a.Connection.TokenLabel + ". Copy it again")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := c.Connect(ctx, token)
	out.Kind = kind
	return out, err
}

// maxConnectionName bounds the name of a connection.
const maxConnectionName = 60

// keepConnection stores a connection with its token. The same thing at the
// provider again is the same connection with a new token; it keeps its name
// unless another one is given.
func (s *Server) keepConnection(tx *store.Tx, c model.Connection, name, token string) (model.Connection, error) {
	have, err := tx.ConnectionTo(c.Kind, c.ExternalID)
	switch {
	case err == nil:
		c.ID, c.CreatedAt, c.Name = have.ID, have.CreatedAt, have.Name
	case !errors.Is(err, store.ErrNotFound):
		return c, err
	}
	if name != "" {
		c.Name = name
	}
	if c.Name == "" {
		c.Name = c.ExternalID
	}
	return s.storeConnection(tx, c, token)
}

// storeConnection stores a connection with a new token, and has the pools
// that use it tried and their usage read with it at once.
func (s *Server) storeConnection(tx *store.Tx, c model.Connection, token string) (model.Connection, error) {
	c, err := tx.SaveConnection(c)
	if err != nil {
		return c, err
	}
	if err := s.d.Box.Put(tx, provider.TokenName(c.ID), []byte(token)); err != nil {
		return c, err
	}
	pools, err := poolsWith(tx, c.ID)
	if err != nil {
		return c, err
	}
	for _, p := range pools {
		p.Usage = model.PoolUsage{}
		p.Fails, p.PausedUntil, p.PauseReason = 0, 0, ""
		if err := tx.SavePool(p); err != nil {
			return c, err
		}
	}
	return c, nil
}

type connectionReq struct {
	Kind  string  `json:"kind"`
	Token string  `json:"token"`
	Name  *string `json:"name"`
}

// connectionFailed answers what a provider said about a token.
func connectionFailed(w http.ResponseWriter, err error) {
	msg := sentence(err.Error())
	var fe provider.FieldError
	if errors.As(err, &fe) {
		writeJSON(w, http.StatusBadRequest, apiError{Error: msg, Fields: map[string]string{"token": msg}})
		return
	}
	writeError(w, http.StatusBadGateway, msg)
}

func (q *connectionReq) name(w http.ResponseWriter) (string, bool) {
	if q.Name == nil {
		return "", true
	}
	n := strings.TrimSpace(*q.Name)
	if len(n) > maxConnectionName {
		msg := fmt.Sprintf("Use a name of up to %d characters.", maxConnectionName)
		writeJSON(w, http.StatusBadRequest, apiError{Error: msg, Fields: map[string]string{"name": msg}})
		return "", false
	}
	return n, true
}

// addConnection checks a token of a provider and keeps it.
func (s *Server) addConnection(w http.ResponseWriter, r *http.Request) {
	var req connectionReq
	if !decode(w, r, &req) {
		return
	}
	name, ok := req.name(w)
	if !ok {
		return
	}
	token := strings.TrimSpace(req.Token)
	c, err := s.connect(r.Context(), req.Kind, token)
	if err != nil {
		connectionFailed(w, err)
		return
	}
	if err := s.d.Store.Tx(func(tx *store.Tx) error {
		c, err = s.keepConnection(tx, c, name, token)
		return err
	}); err != nil {
		s.fail(w, err)
		return
	}
	s.changedWorkers()
	writeJSON(w, http.StatusOK, map[string]any{"connection": c})
}

// editConnection renames a connection, or replaces its token with another
// one of the same owner: pools have their runners there.
func (s *Server) editConnection(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req connectionReq
	if !decode(w, r, &req) {
		return
	}
	name, ok := req.name(w)
	if !ok {
		return
	}
	var c model.Connection
	if err := s.d.Store.View(func(tx *store.Tx) error {
		var err error
		c, err = tx.Connection(id)
		return err
	}); err != nil {
		s.fail(w, err)
		return
	}
	token := strings.TrimSpace(req.Token)
	if token != "" {
		is, err := s.connect(r.Context(), c.Kind, token)
		if err == nil && is.ExternalID != c.ExternalID && !strings.HasPrefix(c.ExternalID, model.UnknownOwner) {
			whose := is.Name
			if whose == "" {
				whose = is.ExternalID
			}
			err = provider.FieldError{Field: provider.FieldToken, Message: fmt.Sprintf("This token belongs to %s, not to %s. Connect it as a new one, then choose it in the pools", whose, c.Name)}
		}
		if err != nil {
			connectionFailed(w, err)
			return
		}
		c.ExternalID, c.Scopes = is.ExternalID, is.Scopes
	}
	if name != "" {
		c.Name = name
	}
	taken := false
	if err := s.d.Store.Tx(func(tx *store.Tx) error {
		if _, err := tx.Connection(id); err != nil {
			return err
		}
		if have, err := tx.ConnectionTo(c.Kind, c.ExternalID); err == nil && have.ID != id {
			taken = true
			return nil
		}
		var err error
		if token != "" {
			c, err = s.storeConnection(tx, c, token)
		} else {
			c, err = tx.SaveConnection(c)
		}
		return err
	}); err != nil {
		s.fail(w, err)
		return
	}
	if taken {
		writeError(w, http.StatusConflict, "The owner of this token is connected already. Choose that connection in the pools, then remove this one.")
		return
	}
	s.changedWorkers()
	writeJSON(w, http.StatusOK, map[string]any{"connection": c})
}

// removeConnection forgets a connection, unless a pool uses it.
func (s *Server) removeConnection(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var using []string
	err := s.d.Store.Tx(func(tx *store.Tx) error {
		if _, err := tx.Connection(id); err != nil {
			return err
		}
		pools, err := poolsWith(tx, id)
		if err != nil {
			return err
		}
		for _, p := range pools {
			using = append(using, p.Name)
		}
		if len(using) > 0 {
			return nil
		}
		if s.d.Box != nil {
			if err := s.d.Box.Drop(tx, provider.TokenName(id)); err != nil {
				return err
			}
		}
		return tx.DeleteConnection(id)
	})
	switch {
	case err != nil:
		s.fail(w, err)
		return
	case len(using) > 0:
		writeError(w, http.StatusConflict, fmt.Sprintf("Pools start their runners with it: %s. Choose another connection for them, or remove them, first.", strings.Join(using, ", ")))
		return
	}
	s.changedWorkers()
	writeJSON(w, http.StatusOK, map[string]any{})
}
