//go:build unit

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type memberDeleteRepositoryStub struct {
	adminConsoleRepositoryStub
	member        *service.IAMMember
	memberErr     error
	memberOwnerID int64
	memberUserID  int64
}

func (s *memberDeleteRepositoryStub) GetIAMMember(_ context.Context, ownerID, memberID int64) (*service.IAMMember, error) {
	s.memberOwnerID, s.memberUserID = ownerID, memberID
	return s.member, s.memberErr
}

type memberDeleteAdminStub struct {
	service.AdminService
	deletedIDs []int64
}

func (s *memberDeleteAdminStub) DeleteUser(_ context.Context, userID int64) error {
	s.deletedIDs = append(s.deletedIDs, userID)
	return nil
}

func TestOrganizationConsoleDeleteMember(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name         string
		adminConsole bool
		status       string
		memberErr    error
		adminErr     error
		restricted   bool
		wantStatus   int
	}{
		{name: "system admin deletes archived member", adminConsole: true, status: service.MembershipStatusArchived, wantStatus: http.StatusOK},
		{name: "owner deletes archived member", status: service.MembershipStatusArchived, wantStatus: http.StatusOK},
		{name: "active member requires archiving", adminConsole: true, status: service.MembershipStatusActive, wantStatus: http.StatusConflict},
		{name: "disabled member requires archiving", adminConsole: true, status: service.MembershipStatusDisabled, wantStatus: http.StatusConflict},
		{name: "member outside organization", adminConsole: true, memberErr: service.ErrIAMMemberNotFound, wantStatus: http.StatusNotFound},
		{name: "non admin cannot impersonate owner", adminConsole: true, adminErr: service.ErrInsufficientPerms, wantStatus: http.StatusForbidden},
		{name: "scoped admin key denied", adminConsole: true, restricted: true, wantStatus: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &memberDeleteRepositoryStub{
				adminConsoleRepositoryStub: adminConsoleRepositoryStub{
					detail:          &service.AdminOrganizationDetail{Organization: service.AdminOrganization{ID: 5, OwnerUserID: 9, Status: service.OrganizationStatusActive}},
					detailErr:       tc.adminErr,
					organizationCtx: activeOwnerContext(),
				},
				member:    &service.IAMMember{UserID: 3291, Status: tc.status},
				memberErr: tc.memberErr,
			}
			admin := &memberDeleteAdminStub{}
			h := NewOrganizationHandler(service.NewOrganizationService(repo, nil, &config.Config{}), nil, nil, nil, nil, nil, admin)
			router := gin.New()
			router.Use(func(c *gin.Context) {
				actorID := int64(9)
				if tc.adminConsole {
					actorID = 1
				}
				c.Set(string(servermiddleware.ContextKeyUser), servermiddleware.AuthSubject{UserID: actorID})
				if tc.restricted {
					c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), &adminaccess.Principal{KeyID: "scoped"}))
				}
			})
			path := "/organization/members/3291"
			if tc.adminConsole {
				path = "/admin/organizations/5/console/members/3291"
				router.DELETE("/admin/organizations/:organization_id/console/members/:member_id", h.AdminActAsOrganizationOwner, h.RequireOrganization, h.DeleteArchivedMember)
			} else {
				router.DELETE("/organization/members/:member_id", h.RequireOrganization, h.DeleteArchivedMember)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, path, nil))
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			if tc.wantStatus == http.StatusOK {
				require.Equal(t, []int64{3291}, admin.deletedIDs)
				require.Equal(t, int64(9), repo.memberOwnerID)
				require.Equal(t, int64(3291), repo.memberUserID)
				if tc.adminConsole {
					require.Equal(t, int64(1), repo.detailActorID)
				}
			} else {
				require.Empty(t, admin.deletedIDs)
			}
		})
	}
}
