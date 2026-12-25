package handlers_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/entitlements"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

// testCookieName is the session cookie name used across all handler tests.
const testCookieName = "test_session"

// tenantCtx is the default-tenant context for test fixtures that seed or query
// tenant-scoped models directly (outside the request path, where CON-97's
// scoping hooks would otherwise fail closed). Data created through the
// authenticated API already carries the session's tenant, so this is only for
// direct DB/repo access in tests.
func tenantCtx() context.Context {
	return tenantctx.With(context.Background(), models.DefaultTenantID)
}

func TestHandlers(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Handlers Suite")
}

// seedTenantUser inserts a user in the default tenant directly, bypassing the
// (now auth-gated) POST /api/users route — since CON-97, signup is the only
// HTTP path that creates the first user. Login via POST /api/sessions still
// works because the user row exists. The default tenant is seeded by the
// foundation migration, so it is always present in a migrated test DB.
func seedTenantUser(db *bun.DB, name, email, password string) *models.User {
	GinkgoHelper()
	// Default to member: only the CON-26 team-management endpoints care about the
	// role, and the endpoints most tests exercise are not role-gated. Tests that
	// need an owner caller use seedTenantUserWithRole.
	return seedTenantUserWithRole(db, name, email, password, models.RoleMember)
}

// seedTenantUserWithRole is seedTenantUser with an explicit role, for the CON-26
// owner/member authorization tests.
func seedTenantUserWithRole(db *bun.DB, name, email, password, role string) *models.User {
	GinkgoHelper()
	hash, err := models.HashPassword(password)
	Expect(err).NotTo(HaveOccurred())
	id, err := models.NewID()
	Expect(err).NotTo(HaveOccurred())
	// Since CON-147 the credential lives on an accounts row; the users row is a
	// per-(account, tenant) membership FKing that account. Seed the account first
	// (1:1 with the user id here) so the NOT NULL account_id FK holds.
	acct := &models.Account{
		ID:           id,
		Email:        email,
		PasswordHash: hash,
		Name:         name,
	}
	_, err = db.NewInsert().Model(acct).Exec(context.Background())
	Expect(err).NotTo(HaveOccurred())
	u := &models.User{
		ID:        id,
		AccountID: id,
		TenantID:  models.DefaultTenantID,
		Name:      name,
		Email:     email,
		Role:      role,
	}
	_, err = db.NewInsert().Model(u).Exec(context.Background())
	Expect(err).NotTo(HaveOccurred())
	return u
}

// quotaErrorHandler mirrors the production error handler for what handler
// tests check: a *QuotaExceededError is a 402 entitlement_exceeded, a
// *fiber.Error keeps its code, anything else is a 500.
func quotaErrorHandler(c *fiber.Ctx, err error) error {
	if qe, ok := errors.AsType[*entitlements.QuotaExceededError](err); ok {
		return c.Status(fiber.StatusPaymentRequired).JSON(fiber.Map{"error": "entitlement_exceeded", "feature": qe.Key})
	}
	code := fiber.StatusInternalServerError
	if fe, ok := errors.AsType[*fiber.Error](err); ok {
		code = fe.Code
	}
	return c.Status(code).JSON(fiber.Map{"error": err.Error()})
}

// seedTenantOwner inserts a workspace on tier with one owner, whose account
// id is also its membership id and who signs in with email and password.
func seedTenantOwner(db *bun.DB, tenantID, name, slug, tier, ownerID, ownerName, email, password string) {
	GinkgoHelper()
	ctx := context.Background()
	now := time.Now().UTC()
	_, err := db.NewInsert().Model(&models.Tenant{ID: tenantID, Name: name, Slug: slug, TierID: tier, CreatedAt: now, UpdatedAt: now}).Exec(ctx)
	Expect(err).NotTo(HaveOccurred())
	hash, err := models.HashPassword(password)
	Expect(err).NotTo(HaveOccurred())
	_, err = db.NewInsert().Model(&models.Account{ID: ownerID, Email: email, PasswordHash: hash, Name: ownerName}).Exec(ctx)
	Expect(err).NotTo(HaveOccurred())
	_, err = db.NewInsert().Model(&models.User{ID: ownerID, AccountID: ownerID, TenantID: tenantID, Name: ownerName, Email: email, Role: models.RoleOwner}).Exec(ctx)
	Expect(err).NotTo(HaveOccurred())
}
