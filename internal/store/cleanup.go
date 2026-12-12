package store

import "context"

// BusyAppServices lists the Swarm service names of apps with a deployment
// queued or running. Disk cleanup leaves their images alone until it ends.
func (s *Store) BusyAppServices(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT p.name || '_' || a.name FROM deployments d
		JOIN apps a ON a.id=d.app_id JOIN projects p ON p.id=a.project_id
		WHERE d.status IN ('queued','running')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
