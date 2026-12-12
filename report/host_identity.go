package report

// Host IDs identify delayed metadata effects. Once issued they must never be
// reused, including after a host is purged and subsequently rediscovered.
func (s *Store) ensureHostIdentity() error {
	_, err := s.db.Exec(`
 CREATE TRIGGER IF NOT EXISTS record_host_id_high_water AFTER INSERT ON hosts BEGIN
 INSERT INTO progress(key,value) VALUES('host-id-high-water',NEW.id)
 ON CONFLICT(key) DO UPDATE SET value=max(CAST(value AS INTEGER),NEW.id);
 END;
 INSERT OR IGNORE INTO progress(key,value) SELECT 'host-id-high-water',coalesce(max(id),0) FROM hosts;`)
	return err
}
