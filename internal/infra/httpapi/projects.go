// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"

	"github.com/Work-Fort/Starport/internal/domain"
)

type projectList struct {
	Principal domain.Principal `json:"principal"`
	Projects  []projectAccess  `json:"projects"`
}

type projectAccess struct {
	ProjectID          string                                        `json:"project_id"`
	Permissions        []domain.Permission                           `json:"permissions"`
	InstallationGrants map[domain.InstallationID][]domain.Permission `json:"installation_grants"`
}

// projects tells callers where they may read something, and what else they may do
// there. It says nothing about other projects.
func (a *API) projects(mux *http.ServeMux, identify Identify) {
	mux.HandleFunc("GET /api/v1/projects", func(w http.ResponseWriter, r *http.Request) {
		who, err := identify(r)
		var found []domain.ProjectAccess
		if err == nil {
			found, err = a.Service.Projects(r.Context(), who)
		}
		if err != nil {
			refuse(w, err)
			return
		}
		out := projectList{Principal: who, Projects: each(found, func(p domain.ProjectAccess) projectAccess {
			// Never null in JSON.
			grants := map[domain.InstallationID][]domain.Permission{}
			for id, have := range p.InstallationGrants {
				grants[id] = append([]domain.Permission{}, have...)
			}
			return projectAccess{ProjectID: p.ProjectID, Permissions: append([]domain.Permission{}, p.Permissions...), InstallationGrants: grants}
		})}
		writeCached(w, http.StatusOK, "private, no-store", out)
	})
}
