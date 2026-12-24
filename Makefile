include config.mk

.PHONY: all build run test fmt fmt-check lint vuln release ci clean install uninstall generate panel panel-check

all: build

$(TAILWIND):
	@mkdir -p tools
	@arch=$$(uname -m); \
	case "$$arch" in \
		x86_64|amd64) bin="tailwindcss-linux-x64"; expected="$(TAILWIND_SHA256_X64)" ;; \
		aarch64|arm64) bin="tailwindcss-linux-arm64"; expected="$(TAILWIND_SHA256_ARM64)" ;; \
		*) echo "Unsupported architecture: $$arch" >&2; exit 1 ;; \
	esac; \
	rm -f "$(TAILWIND).tmp"; \
	if curl -fsSL -o "$(TAILWIND).tmp" "https://github.com/tailwindlabs/tailwindcss/releases/download/$(TAILWIND_VERSION)/$$bin" && \
	   echo "$$expected  $(TAILWIND).tmp" | sha256sum -c - && \
	   mv "$(TAILWIND).tmp" "$(TAILWIND)" && \
	   chmod +x "$(TAILWIND)"; then \
		true; \
	else \
		rm -f "$(TAILWIND).tmp"; \
		exit 1; \
	fi

generate: $(TAILWIND)
	$(TEMPL) generate
	$(TAILWIND) -i assets/input.css -o assets/app.css --minify

build: generate
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(APP) ./cmd/$(APP)

run: generate
	$(GO) run ./cmd/$(APP) -env $(ENV_FILE)

test: generate
	$(GO) test -race -count=1 ./...

fmt:
	$(GO) fmt ./...
	$(TEMPL) fmt internal/views

fmt-check:
	@unformatted=$$(gofmt -l .); if [ -n "$$unformatted" ]; then echo "Unformatted Go files:"; echo "$$unformatted"; exit 1; fi
	$(TEMPL) fmt -fail internal/views

lint: generate
	$(GO) vet ./...
	$(GO) tool staticcheck ./...

vuln: generate
	$(GO) tool govulncheck ./...

# The panel is committed, so only changing it needs Rust. These run from panel/
# for the toolchain it pins.
$(PACKER):
	cd panel && cargo install --locked --git $(VIEWER_REPO) --rev $(VIEWER_REV) --root ../tools spatial_viewer_pack

panel: $(PACKER)
	cd panel && ../$(PACKER) pack --manifest-path Cargo.toml --out panel.wasm --update-manifest ../spatial-plugin.toml --module-id panel

panel-check:
	cd panel && cargo fmt --check
	cd panel && cargo clippy --locked --all-targets -- -D warnings
	cd panel && cargo test --locked

release: build
	cd bin && sha256sum $(APP) > sha256sums.txt

ci: fmt-check lint test build vuln

clean:
	rm -rf bin
	rm -f assets/app.css internal/views/*_templ.go

install: build
	install -Dm755 bin/$(APP) $(DESTDIR)$(PREFIX)/bin/$(APP)

uninstall:
	rm -f $(DESTDIR)$(PREFIX)/bin/$(APP)
