# verify Makefile.
#
# The verifier must remain pure Go for reproducible buyer-side binaries.
# Cross-compilation targets set GOOS, GOARCH, and CGO_ENABLED explicitly.
#
# Two names, one CLI: malibu-verify (cmd/malibu-verify) and the original
# macprovider-verify (cmd/macprovider-verify, kept for backward compatibility).

BINARY := macprovider-verify
CMD := ./cmd/macprovider-verify
MALIBU_BINARY := malibu-verify
MALIBU_CMD := ./cmd/malibu-verify
DIST_DIR := dist

.PHONY: build build-malibu build-macprovider build-all test vet clean

build: build-malibu build-macprovider

build-malibu:
	CGO_ENABLED=0 go build -o $(MALIBU_BINARY) $(MALIBU_CMD)

build-macprovider:
	CGO_ENABLED=0 go build -o $(BINARY) $(CMD)

build-all: clean
	mkdir -p $(DIST_DIR)
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -o $(DIST_DIR)/$(BINARY)-darwin-arm64 $(CMD)
	GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 go build -o $(DIST_DIR)/$(BINARY)-darwin-amd64 $(CMD)
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o $(DIST_DIR)/$(BINARY)-linux-amd64 $(CMD)
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -o $(DIST_DIR)/$(MALIBU_BINARY)-darwin-arm64 $(MALIBU_CMD)
	GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 go build -o $(DIST_DIR)/$(MALIBU_BINARY)-darwin-amd64 $(MALIBU_CMD)
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o $(DIST_DIR)/$(MALIBU_BINARY)-linux-amd64 $(MALIBU_CMD)

test:
	go test ./...

vet:
	go vet ./...

clean:
	rm -f $(BINARY) $(MALIBU_BINARY)
	rm -rf $(DIST_DIR)
