.PHONY: all test test-dsh build-local build-release build-ide package-vsix release clean

DIST_DIR := dist
LDFLAGS := -s -w

all: test build-local build-ide

test:
	go test -v ./...

build-local:
	@mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(DIST_DIR)/qoder-codecount ./cmd/qoder-codecount
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(DIST_DIR)/qoder-codecount-server ./cmd/qoder-codecount-server

build-release:
	@mkdir -p $(DIST_DIR)
	# Client binaries (Windows + Linux amd64/arm64 + macOS arm64)
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o $(DIST_DIR)/qoder-codecount-windows-amd64.exe ./cmd/qoder-codecount
	CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o $(DIST_DIR)/qoder-codecount-linux-amd64 ./cmd/qoder-codecount
	CGO_ENABLED=0 GOOS=linux   GOARCH=arm64 go build -ldflags="$(LDFLAGS)" -o $(DIST_DIR)/qoder-codecount-linux-arm64 ./cmd/qoder-codecount
	CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64 go build -ldflags="$(LDFLAGS)" -o $(DIST_DIR)/qoder-codecount-darwin-arm64 ./cmd/qoder-codecount
	# Server binaries (Linux amd64/arm64 + Windows amd64)
	CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o $(DIST_DIR)/qoder-codecount-server-linux-amd64 ./cmd/qoder-codecount-server
	CGO_ENABLED=0 GOOS=linux   GOARCH=arm64 go build -ldflags="$(LDFLAGS)" -o $(DIST_DIR)/qoder-codecount-server-linux-arm64 ./cmd/qoder-codecount-server
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o $(DIST_DIR)/qoder-codecount-server-windows-amd64.exe ./cmd/qoder-codecount-server

build-ide:
	cd ide-extension && npm install && npm run compile

test-dsh:
	node --test tests/dsh_plugin.cjs

package-vsix: build-ide
	@mkdir -p $(DIST_DIR)
	cd ide-extension && npx --yes @vscode/vsce package --no-dependencies --allow-missing-repository -o ../$(DIST_DIR)/qoder-codecount-ide.vsix

release:
	bash scripts/release.sh "$(DIST_DIR)"

clean:
	rm -rf $(DIST_DIR) ide-extension/out
