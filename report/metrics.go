package report

// Performance reports bounded connection-pool diagnostics without querying rows.
func (s *Store) Performance() map[string]int64 {
	v := s.db.Stats()
	return map[string]int64{"connections_open": int64(v.OpenConnections), "connections_in_use": int64(v.InUse), "connections_idle": int64(v.Idle), "connection_waits": v.WaitCount, "connection_wait_nanoseconds": v.WaitDuration.Nanoseconds(), "connections_closed_idle": v.MaxIdleClosed, "connections_closed_lifetime": v.MaxLifetimeClosed}
}
