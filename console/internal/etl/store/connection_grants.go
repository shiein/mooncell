package store

import (
	"database/sql"
	"errors"
)

// ConnectionGrants contains the users allowed to use one ETL connection.
func (s *Store) ConnectionGrants(id string) (map[string]string, error) {
	return s.readConnectionGrants("SELECT username, access_mode FROM etl_connection_grants WHERE connection_id=?", id)
}

func (s *Store) GrantedConnections(user string) (map[string]string, error) {
	return s.readConnectionGrants("SELECT connection_id, access_mode FROM etl_connection_grants WHERE username=?", user)
}

func (s *Store) readConnectionGrants(query, key string) (map[string]string, error) {
	rows, err := s.db.Query(query, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, mode string
		if err := rows.Scan(&id, &mode); err != nil {
			return nil, err
		}
		out[id] = mode
	}
	return out, rows.Err()
}

func (s *Store) SetConnectionGrants(id string, grants map[string]string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRow("SELECT 1 FROM etl_connections WHERE id=?", id).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if _, err := tx.Exec("DELETE FROM etl_connection_grants WHERE connection_id=?", id); err != nil {
		return err
	}
	for user, mode := range grants {
		if _, err := tx.Exec("INSERT INTO etl_connection_grants(connection_id, username, access_mode) VALUES(?,?,?)", id, user, mode); err != nil {
			return err
		}
	}
	return tx.Commit()
}
