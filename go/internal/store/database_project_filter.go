package store

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"reflect"
)

// Resolve catalog and alias identities within the caller's read snapshot.
func HistoryProjectFilter(db Queryer, query string) (func(string, string, string) bool, error) {
	view, err := readProjectCatalog(db, true)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{query: true}
	rows, err := db.Query("SELECT bundle_id FROM project_catalog WHERE project_key=?1 UNION SELECT canonical_id FROM project_aliases WHERE bundle_id=?1", query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	matches := func(p string) bool { return core.ProjectPathMatches(p, query) }
	host := ""
	var identities []core.RepositoryIdentity
	for _, loc := range view.Locations {
		if matches(loc.Directory) || matches(loc.CheckoutRoot) || matches(loc.RepositoryRoot) {
			if host != "" && host != loc.Host {
				return nil, ErrAmbiguousProjectPath
			}
			host = loc.Host
			identities = append(identities, loc.Identity)
		}
	}
	for _, p := range view.Projects {
		for _, repo := range p.Project.Bundle.Repositories {
			if repo.Local != nil && matches(*repo.Local) {
				ids[p.BundleID] = true
			}
		}
		for _, id := range p.Project.Identities {
			for _, wanted := range identities {
				if reflect.DeepEqual(id, wanted) {
					ids[p.BundleID] = true
				}
			}
		}
	}
	return func(_, dir, bundle string) bool { return ids[bundle] || matches(dir) }, nil
}
