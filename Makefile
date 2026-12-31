.PHONY: build run lint test test-remote test-affected test-integration evals coverage _ginkgo _air _pg-test-up tidy docker docker-genkit clean openapi genkit proto

GINKGO_FLAGS = --github-output -randomize-all -randomize-suites -race -trace -procs=4 -poll-progress-after=10s -poll-progress-interval=10s

# Packages `make test` runs. The full run (CI's) recurses and reports coverage;
# a narrower list (`make test-remote PKGS=…`, `make test-affected`) runs just
# those packages, without coverage, which instruments every package and is the
# slow part.
PKGS ?= ./...
ifeq ($(strip $(PKGS)),./...)
TEST_SCOPE_FLAGS = -r --cover --coverpkg=./... --coverprofile=coverage.out --covermode=atomic --output-dir=.
endif

# Postgres for the unit suite (CON-87 WS5). A throwaway pgvector container on
# host port 5433 — avoids clashing with a dev `docker compose` on 5432 — with
# max_connections bumped because each test provisions its own database.
# Container and port are overridable so parallel runs (one per worktree) on the
# same Docker host don't remove each other's database.
PG_TEST_CONTAINER ?= ogen-test-pg
PG_TEST_PORT ?= 5433
PG_TEST_DSN = postgres://ogen:ogen@localhost:$(PG_TEST_PORT)/postgres?sslmode=disable

# ── Go ────────────────────────────────────────────────────────────────────────
build:
	go build -o server ./cmd/server

run: _air
	air

_air:
	go install github.com/air-verse/air@latest

_ginkgo:
	go install github.com/onsi/ginkgo/v2/ginkgo

# Containers are removed with -v: their anonymous pgdata volumes otherwise
# outlive them and pile up until the Docker disk fills.
_pg-test-up:
	@docker rm -fv $(PG_TEST_CONTAINER) >/dev/null 2>&1 || true
	@docker run -d --name $(PG_TEST_CONTAINER) \
		-e POSTGRES_USER=ogen -e POSTGRES_PASSWORD=ogen -e POSTGRES_DB=postgres \
		-p $(PG_TEST_PORT):5432 pgvector/pgvector:pg17 -c max_connections=500 >/dev/null
	@printf "Waiting for postgres"; \
	tries=30; \
	until docker exec $(PG_TEST_CONTAINER) pg_isready -U ogen >/dev/null 2>&1; do \
		tries=$$((tries - 1)); \
		[ $$tries -le 0 ] && { echo " timed out"; docker rm -fv $(PG_TEST_CONTAINER) >/dev/null 2>&1; exit 1; }; \
		printf '.'; sleep 1; \
	done; echo " ready"

test: _ginkgo _pg-test-up
	@TEST_DATABASE_DSN="$(PG_TEST_DSN)" ginkgo $(GINKGO_FLAGS) --skip-package=integration $(TEST_SCOPE_FLAGS) $(PKGS); \
	EXIT=$$?; \
	docker rm -fv $(PG_TEST_CONTAINER) >/dev/null 2>&1; \
	$(if $(TEST_SCOPE_FLAGS),[ $$EXIT -eq 0 ] && go tool cover -func=coverage.out;) \
	exit $$EXIT

# Runs `make test` on another machine over SSH (REMOTE_HOST, default mac2),
# passing PKGS through.
test-remote:
	@PKGS="$(PKGS)" scripts/test-remote.sh

# Runs `make test-remote` on just the packages this branch changes and the
# packages whose tests import them (scripts/affected-packages.sh); CI still
# runs everything. BASE sets the branch point (default origin/main).
test-affected:
	@pkgs=$$(scripts/affected-packages.sh) || exit 1; \
	pkgs=$$(printf '%s' "$$pkgs" | tr '\n' ' '); \
	if [ -z "$$pkgs" ]; then echo "No Go package changed since $${BASE:-origin/main}; nothing to test."; exit 0; fi; \
	echo "Testing: $$pkgs"; \
	PKGS="$$pkgs" scripts/test-remote.sh

test-integration:
	docker compose -f docker-compose.integration.yml up -d
	@printf "Waiting for minio"; \
	timeout=60; \
	until curl -sf http://localhost:9100/minio/health/live >/dev/null 2>&1; do \
		timeout=$$((timeout - 2)); \
		[ $$timeout -le 0 ] && { echo " timed out"; docker compose -f docker-compose.integration.yml down; exit 1; }; \
		printf '.'; sleep 2; \
	done; echo " ready"
	@printf "Waiting for postgres"; \
	timeout=60; \
	until docker compose -f docker-compose.integration.yml exec -T postgres pg_isready -U ogen -d ogen >/dev/null 2>&1; do \
		timeout=$$((timeout - 2)); \
		[ $$timeout -le 0 ] && { echo " timed out"; docker compose -f docker-compose.integration.yml down; exit 1; }; \
		printf '.'; sleep 2; \
	done; echo " ready"
	@# The embedding + chunking suites hit the live Gemini Embedding API and Skip
	@# unless GEMINI_API_KEY is set; it is inherited from the environment here.
	TEST_DATABASE_DSN="postgres://ogen:ogen@localhost:5432/postgres?sslmode=disable" \
	GEMINI_API_KEY="$$GEMINI_API_KEY" \
		go test -tags integration -v -count=1 -timeout 180s ./src/integration/...; \
	EXIT=$$?; \
	docker compose -f docker-compose.integration.yml down; \
	exit $$EXIT

# The assistant's per-pack evals: does a message from a screen reach the tool it
# should? One live orchestrator call per case, no tool runs, no database. Needs
# ANTHROPIC_API_KEY; EVAL_MODEL_ID overrides the orchestrator model.
evals:
	go test -tags evals -count=1 -v -run TestPackEvals ./src/genkit/flows/assistant/packs/

tidy:
	go mod tidy

# Lints the whole repo, integration tests included (see .golangci.yml). Install the
# binary per https://golangci-lint.run/welcome/install/ (v2.6+).
lint:
	golangci-lint run ./...

# ── Protobuf / gRPC ──────────────────────────────────────────────────────────
# All seven contracts (tenants, secrets, pdf, video, documents, audio, image)
# live in the shared buf.build/ogen-app/proto module (CON-220). Regenerate the Go
# stubs under gen/ from a pinned version; bump PROTO_VERSION to adopt a new
# contract, then `make proto` and commit gen/. documents.v1 was added in v1.1.0
# (CON-280); audio.v1 + the shared Anchor's ANCHOR_KIND_TIME in v1.2.0 (CON-282);
# image.v1 + the shared Anchor's ANCHOR_KIND_IMAGE_REGION + bbox in v1.3.0
# (CON-281); plans.v1 (PlanAdminService) in v1.4.0 (CON-294); plans.v1
# DeleteTierVersion + ListTierVersionAssignments + retire reassignment in v1.5.0
# (CON-297); image.v1 RejectedCode enum + rejected_code fields in v1.6.0 (CON-281);
# email.v1 (EmailAdminService) in v1.7.0 (CON-298); announcements.v1
# (AnnouncementAdminService) in v1.8.0 (CON-230); NotifyOperatorsTenantRegistered
# on EmailAdminService in v1.9.0 (CON-229); modelconfig.v1 in v1.10.0 (CON-308);
# modelconfig.v1 vision_input/audio_input + FlowSlot.vendors in v1.11.0 (CON-310);
# billing.v1 (BillingAdminService) + Tenant.billing_status in v1.17.0 (CON-322;
# v1.13–v1.16 added the river-service jobs.v1 / jobrpc.v1 contracts, CON-332);
# tenantinvites.v1 (TenantInviteAdminService) + billing.v1 SetComplimentary in
# v1.18.0 (CON-333); billing.v1 variant mapping RPCs + AttentionItem
# tier_version_price_id in v1.19.0 (CON-404); plans.v1 PublishTierVersion
# supersede in v1.20.0 (CON-411); jobs.v1 args for the billing, distill and
# weekly-report kinds in v1.21.0 and BuildWeeklyReportArgs in v1.22.0 (CON-332);
# receipts.v1 (ReceiptService), billing.v1 ListPayments and the jobs.v1
# receipt-notification args in v1.23.0 (CON-415); vendorcost.v1
# (VendorCostService) in v1.24.0 (CON-435); billing.v1 product mapping,
# InvalidateSubscriptions(scope), Payment FX fields and optional USD amounts,
# and the jobs.v1 billing_apply_scheduled_change deprecation in v1.27.0
# (CON-531, Polar); platforms.v1 PlatformCapabilities + PlatformAudience in
# v1.28.0 (CON-589, Telegram); feedback.v1 (FeedbackAdminService) and the
# jobrpc.v1 sweep list in v1.29.0 (CON-601); jobs.v1
# DetectExpiringConnectionsTenantArgs in v1.30.0 (CON-629); email.v1
# MarketingAdminService and jobs.v1 SendEmailArgs contact_id + topic in v1.31.0
# (CON-660)
# — publish the proto repo tag before `make proto` can resolve it. To try an untagged change, generate from a local checkout:
# make proto PROTO_SOURCE=../proto/proto
PROTO_MODULE  := buf.build/ogen-app/proto
PROTO_VERSION := v1.34.0
PROTO_SOURCE  ?= $(PROTO_MODULE):$(PROTO_VERSION)

proto:
	buf generate $(PROTO_SOURCE)

# ── OpenAPI ──────────────────────────────────────────────────────────────────
openapi:
	go install github.com/swaggo/swag/cmd/swag@latest
	swag init -g main.go -d cmd/server,src/transport/handlers,src/domain/models,src/domain/ideafit,src/domain/campaignphase,src/domain/platforms,src/domain/entitlements,src/domain/language,src/infra/secrets,src/infra/repository,src/infra/publishers/zernio,src/genkit/flows/post_quality,src/usecase/activity/report,src/usecase/assets,src/usecase/branddistill,src/genkit/flows/campaign_assistant,src/usecase/campaign_actions/calendarcheck,src/usecase/campaign_actions/overview,src/usecase/campaign_actions/state,src/usecase/campaign_actions/summaries,src/usecase/loginsecurity,src/usecase/linkpreview,src/usecase/oauthlogin,src/usecase/billing,src/usecase/signupaccess,src/usecase/telegramconnect,src/usecase/feedback -o docs --outputTypes go,json

# ── Genkit ───────────────────────────────────────────────────────────────────
genkit:
	npx genkit start -- go run ./cmd/server

# ── Docker ───────────────────────────────────────────────────────────────────
docker:
	docker build -t ogen .

docker-genkit:
	docker compose -f docker-compose.genkit.yml up --build

# ── Cleanup ──────────────────────────────────────────────────────────────────
clean:
	rm -f server
	# rm -rf data/*
	rm -f coverage.out
