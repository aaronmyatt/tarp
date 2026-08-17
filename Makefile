# tarp build automation. Run `make hooks` once per clone.
# Ref: https://www.gnu.org/software/make/manual/make.html
.PHONY: build test test-integration lint fmt hooks clean

# CGO_ENABLED=0 is the release invariant (design §2): pure-Go SQLite keeps
# cross-compilation a plain GOOS/GOARCH matter.
build:
	CGO_ENABLED=0 go build -trimpath -o bin/tarp ./cmd/tarp

# -race needs cgo on darwin, so tests run with the default toolchain settings;
# only release builds pin CGO off. Ref: https://go.dev/doc/articles/race_detector
test:
	go test -race ./...

# Integration tests (//go:build integration) spawn a real tmux on an isolated
# socket (-L) with -f /dev/null; they never touch your own sessions.
test-integration:
	go test -race -tags integration ./...

# Full lint at the most pedantic setting; zero findings is the merge bar.
lint:
	golangci-lint run

fmt:
	golangci-lint fmt

# Point git at the checked-in hooks (single-slice rule, fmt/vet, lint/test).
# Ref: https://git-scm.com/docs/git-config#Documentation/git-config.txt-corehooksPath
hooks:
	git config core.hooksPath .githooks
	chmod +x .githooks/pre-commit .githooks/pre-push

clean:
	rm -rf bin
