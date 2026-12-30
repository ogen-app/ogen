package server

import (
	"google.golang.org/grpc"

	emailv1 "github.com/ogen-app/ogen/gen/email/v1"
)

// registerMarketingAdmin wires email.v1 MarketingAdminService. With no
// dependencies (nil) the service answers Unimplemented. emails reads a Sent
// log email as the tenant Emails tab does.
func registerMarketingAdmin(srv *grpc.Server, d *MarketingAdmin, emails *emailAdminService) {
	if d == nil {
		return
	}
	emailv1.RegisterMarketingAdminServiceServer(srv, &marketingAdminService{d: *d, emails: emails})
}
