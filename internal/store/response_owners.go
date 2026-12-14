package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
)

type ResponseOwner struct {
	ProviderID  int64
	EvidenceKey string
}

func responseHash(id string) string {
	v := sha256.Sum256([]byte(id))
	return hex.EncodeToString(v[:])
}

func (s *Store) RememberResponse(id string, owner ResponseOwner) error {
	_, err := s.db.Exec(`INSERT INTO response_owners(id_hash,provider_id,evidence_key,expires_at) VALUES(?,?,?,datetime('now','+30 days'))
		ON CONFLICT(id_hash) DO UPDATE SET ambiguous=(response_owners.ambiguous OR response_owners.provider_id != excluded.provider_id OR response_owners.evidence_key != excluded.evidence_key),
		expires_at=excluded.expires_at`, responseHash(id), owner.ProviderID, owner.EvidenceKey)
	return err
}

func (s *Store) ResponseOwner(id string) (ResponseOwner, bool, error) {
	var owner ResponseOwner
	err := s.db.QueryRow(`SELECT provider_id,evidence_key FROM response_owners WHERE id_hash=? AND NOT ambiguous AND expires_at>datetime('now')`, responseHash(id)).Scan(&owner.ProviderID, &owner.EvidenceKey)
	if errors.Is(err, sql.ErrNoRows) {
		return owner, false, nil
	}
	return owner, err == nil, err
}

func (s *Store) ForgetResponse(id string) error {
	_, err := s.db.Exec("DELETE FROM response_owners WHERE id_hash=?", responseHash(id))
	return err
}
