// SPDX-License-Identifier: Apache-2.0

package sqlstore_test

import (
	"reflect"
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
)

func TestProjects(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		must(t, s.ApplyOperator(t.Context(), domain.Operator{Grants: []domain.Grant{
			// Neither the order nor a repetition shows.
			{Principal: "user:ann", ProjectID: "prj_b", Permission: domain.PermissionWrite},
			{Principal: "user:ann", ProjectID: "prj_b", Permission: domain.PermissionRunJob},
			{Principal: "user:ann", ProjectID: "prj_b", Permission: domain.PermissionRead},
			{Principal: "user:ann", ProjectID: "prj_b", Permission: domain.PermissionRead},
			{Principal: "user:ann", ProjectID: "prj_a", Installation: "spi_2", Permission: domain.PermissionRead},
			{Principal: "user:ann", ProjectID: "prj_a", Installation: "spi_1", Permission: domain.PermissionRunJob},
			// Upper case sorts first, whatever the locale of the database.
			{Principal: "user:ann", ProjectID: "PRJ_z", Permission: domain.PermissionAdmin},
			// These don't include reading.
			{Principal: "user:ann", ProjectID: "prj_c", Permission: domain.PermissionRunJob},
			{Principal: "user:ann", ProjectID: "prj_d", Installation: "spi_3", Permission: domain.PermissionPublishExternal},
			{Principal: "user:bob", ProjectID: "prj_a", Permission: domain.PermissionAdmin},
			{Principal: "user:bob", ProjectID: "prj_e", Permission: domain.PermissionAdmin},
		}}))
		none := map[domain.InstallationID][]domain.Permission{}
		for who, want := range map[domain.Principal][]domain.ProjectAccess{
			"user:ann": {
				{ProjectID: "PRJ_z", Permissions: []domain.Permission{domain.PermissionAdmin}, InstallationGrants: none},
				{ProjectID: "prj_a", InstallationGrants: map[domain.InstallationID][]domain.Permission{
					"spi_1": {domain.PermissionRunJob}, "spi_2": {domain.PermissionRead}}},
				{ProjectID: "prj_b", Permissions: []domain.Permission{domain.PermissionRead, domain.PermissionRunJob, domain.PermissionWrite}, InstallationGrants: none},
			},
			"user:bob": {
				{ProjectID: "prj_a", Permissions: []domain.Permission{domain.PermissionAdmin}, InstallationGrants: none},
				{ProjectID: "prj_e", Permissions: []domain.Permission{domain.PermissionAdmin}, InstallationGrants: none},
			},
			"user:eve": nil,
			"":         nil,
		} {
			got, err := s.Projects(t.Context(), who)
			must(t, err)
			if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
				t.Errorf("%q: got %+v, want %+v", who, got, want)
			}
		}
	})
}
