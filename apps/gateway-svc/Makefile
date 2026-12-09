# gateway-svc — service-scoped Makefile.

ROOT           := $(abspath $(dir $(lastword $(MAKEFILE_LIST)))/../..)
SVC_DIR        := $(ROOT)/apps/gateway-svc
DIST           := $(ROOT)/dist
GATEWAY_BIN    := $(DIST)/gateway-svc
MOCKSWITCH_BIN := $(DIST)/mockswitch

ifneq (,$(wildcard $(ROOT)/.env))
include $(ROOT)/.env
export
endif

ifneq (,$(wildcard $(SVC_DIR)/.env))
include $(SVC_DIR)/.env
export
endif

.DEFAULT_GOAL := help

##@ General
.PHONY: help
help:  ## Show this help
	@awk 'BEGIN {FS = ":.*##"; printf "\ngateway-svc targets:\n"} \
		/^[a-zA-Z0-9_-]+:.*?##/ { printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2 } \
		/^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) }' $(MAKEFILE_LIST)

##@ Build
.PHONY: build
build:  ## Build gateway-svc and mockswitch binaries
	cd $(ROOT) && pnpm exec nx run gateway-svc:build

.PHONY: test
test:  ## Run gateway-svc tests with race detector
	cd $(ROOT) && pnpm exec nx run gateway-svc:test

##@ Run
.PHONY: run-server
run-server: $(GATEWAY_BIN)  ## Run the gateway gRPC server + Temporal worker
	cd $(ROOT) && $(GATEWAY_BIN)

.PHONY: run-mockswitch
run-mockswitch: $(MOCKSWITCH_BIN)  ## Run the standalone mock interbank switch HTTP server
	cd $(ROOT) && $(MOCKSWITCH_BIN)

##@ Smoke
.PHONY: smoke
smoke:  ## Print example grpcurl invocations
	@printf '%s\n' \
		'# health check' \
		'grpcurl -plaintext localhost:9091 grpc.health.v1.Health/Check' \
		'' \
		'# initiate outbound bank transfer' \
		'grpcurl -plaintext \' \
		'  -H "x-tenant-id: tenant-dev" \' \
		'  -H "x-actor-subject: dev-user" \' \
		'  -d @ localhost:9091 fintech.gateway.v1.GatewayService/InitiateOutboundTransfer <<EOF' \
		'{' \
		'  "idempotency_key": "smoke-$$(date +%s)",' \
		'  "user_account_id": "11111111-1111-1111-1111-111111111111",' \
		'  "amount":          "100.0000",' \
		'  "currency":        "SGD",' \
		'  "country":         "SG",' \
		'  "destination_kind":  "paynow_proxy",' \
		'  "destination_token": "+6591234567"' \
		'}' \
		'EOF'

.PHONY: $(GATEWAY_BIN) $(MOCKSWITCH_BIN)
$(GATEWAY_BIN) $(MOCKSWITCH_BIN):
	cd $(ROOT) && pnpm exec nx run gateway-svc:build
