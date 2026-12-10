package store

import (
	"encoding/json"

	"github.com/saschazesiger/CI-Plane/internal/model"
)

// --- connections -----------------------------------------------------------

const connectionCols = `id, kind, external_id, name, scopes, created_at`

func scanConnection(r interface{ Scan(...any) error }) (model.Connection, error) {
	var c model.Connection
	var scopes string
	err := r.Scan(&c.ID, &c.Kind, &c.ExternalID, &c.Name, &scopes, &c.CreatedAt)
	if err == nil {
		err = json.Unmarshal([]byte(scopes), &c.Scopes)
	}
	return c, err
}

// SaveConnection stores a connection, a new one if its ID is 0, and returns
// it with its id.
func (t *Tx) SaveConnection(c model.Connection) (model.Connection, error) {
	if c.Scopes == nil {
		c.Scopes = []string{}
	}
	if c.CreatedAt == 0 {
		c.CreatedAt = t.now()
	}
	scopes, _ := json.Marshal(c.Scopes)
	if c.ID != 0 {
		_, err := t.q.Exec(`UPDATE connections SET external_id=?, name=?, scopes=? WHERE id=?`, c.ExternalID, c.Name, string(scopes), c.ID)
		return c, err
	}
	res, err := t.q.Exec(`INSERT INTO connections(kind, external_id, name, scopes, created_at) VALUES(?,?,?,?,?)`,
		c.Kind, c.ExternalID, c.Name, string(scopes), c.CreatedAt)
	if err != nil {
		return c, err
	}
	c.ID, err = res.LastInsertId()
	return c, err
}

// ConnectionTo returns the connection to something at a provider, by the
// provider's name of it.
func (t *Tx) ConnectionTo(kind, externalID string) (model.Connection, error) {
	c, err := scanConnection(t.q.QueryRow(`SELECT `+connectionCols+` FROM connections WHERE kind=? AND external_id=?`, kind, externalID))
	return c, notFound(err)
}

// Connection returns one connection.
func (t *Tx) Connection(id int64) (model.Connection, error) {
	c, err := scanConnection(t.q.QueryRow(`SELECT `+connectionCols+` FROM connections WHERE id=?`, id))
	return c, notFound(err)
}

// Connections lists the connections, oldest first.
func (t *Tx) Connections() ([]model.Connection, error) {
	rows, err := t.q.Query(`SELECT ` + connectionCols + ` FROM connections ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Connection{}
	for rows.Next() {
		c, err := scanConnection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteConnection removes a connection.
func (t *Tx) DeleteConnection(id int64) error {
	_, err := t.q.Exec(`DELETE FROM connections WHERE id=?`, id)
	return err
}
