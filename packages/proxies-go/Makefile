.PHONY: all build test test-race vet check-cjk clean

BIN_DIR := bin
LDFLAGS := -s -w

all: vet test-race build

build:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/codex-proxy ./cmd/codex-proxy
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/pi-proxy ./cmd/pi-proxy
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/antigravity-proxy ./cmd/antigravity-proxy
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/cc-proxy ./cmd/cc-proxy
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/kimi-proxy ./cmd/kimi-proxy
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/minimax-proxy ./cmd/minimax-proxy
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/grok-proxy ./cmd/grok-proxy
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/dsh-proxy ./cmd/dsh-proxy
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/zcode-proxy ./cmd/zcode-proxy

test:
	go test -count=1 ./...

test-race:
	go test -race -count=1 ./...

vet:
	go vet ./...

check-cjk:
	@python3 -c 'import os, sys; ranges = ((0x3000, 0x30ff), (0x3400, 0x4dbf), (0x4e00, 0x9fff), (0xf900, 0xfaff), (0xff00, 0xffef)); has_cjk = lambda s: any(any(lo <= ord(c) <= hi for lo, hi in ranges) for c in s); hits = []; [hits.append(f"{os.path.join(r, f)}:{i}: {line.strip()}") for r, dirs, files in os.walk(".") for dirs[:] in [[d for d in dirs if d not in (".git", "bin")]] for f in files if f.endswith((".go", ".md", ".mod", ".yml", ".yaml", ".json", ".sh")) or f in ("Makefile", ".gitignore") for i, line in enumerate(open(os.path.join(r, f), encoding="utf-8", errors="ignore"), 1) if has_cjk(line)]; print("\n".join(hits)) if hits else print("check-cjk: 0 CJK matches"); sys.exit(1 if hits else 0)'

clean:
	rm -rf $(BIN_DIR)
