GO ?= go
SBCL ?= sbcl
VERSION ?= 0.1.0
PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin
ASDF_LINK := $(HOME)/.local/share/common-lisp/source/agentlisp
QL_LINK := $(HOME)/quicklisp/local-projects/agentlisp

.PHONY: all build test test-go test-lisp test-e2e test-install install install-lisp install-skills install-all uninstall clean
all: build
build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '-X agentlisp/internal/cli.version=$(VERSION)' -o agentlisp ./cmd/agentlisp

test-lisp:
	$(SBCL) --noinform --no-userinit --no-sysinit --non-interactive \
	  --eval '(require :asdf)' \
	  --eval '(push (truename "./") asdf:*central-registry*)' \
	  --eval '(asdf:load-system :agentlisp-test)' --eval '(agentlisp-test:run-all)'

# Standalone test-go covers all Go packages. In the full suite, run E2E once,
# explicitly and uncached: Go's cache cannot track a separate SBCL image.
GO_TEST_PACKAGES ?= ./...
test-go:
	$(GO) test -race -count=1 $(GO_TEST_PACKAGES)

test-e2e:
	$(GO) test -race -count=1 -v ./tests/e2e/...

test-install:
	./tests/test_install_skills.sh

test: GO_TEST_PACKAGES := ./cmd/... ./internal/...
test: test-lisp test-go test-e2e test-install

install: build
	install -Dm755 agentlisp "$(BINDIR)/agentlisp"

install-lisp:
	mkdir -p "$(dir $(ASDF_LINK))"
	ln -sfnT "$(CURDIR)" "$(ASDF_LINK)"
	@if test -d "$(dir $(QL_LINK))"; then ln -sfnT "$(CURDIR)" "$(QL_LINK)"; fi

install-skills:
	./install-skills.sh
install-all: install install-lisp install-skills

uninstall:
	@cur="$$(readlink -f "$(CURDIR)")"; for link in "$(ASDF_LINK)" "$(QL_LINK)"; do \
	  if test -L "$$link" && test "$$(readlink -f "$$link")" = "$$cur"; then unlink "$$link"; fi; \
	done
	@if test -f "$(BINDIR)/agentlisp"; then unlink "$(BINDIR)/agentlisp"; fi
	./install-skills.sh --uninstall

clean:
	$(RM) ./agentlisp
