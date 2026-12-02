GO ?= go
SBCL ?= sbcl
PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin
ASDF_LINK := $(HOME)/.local/share/common-lisp/source/agentlisp
QL_LINK := $(HOME)/quicklisp/local-projects/agentlisp

.PHONY: all build test test-go test-lisp test-e2e test-install install install-lisp install-skills install-all uninstall clean
all: build
build:
	CGO_ENABLED=0 $(GO) build -trimpath -o agentlisp ./cmd/agentlisp

test-lisp:
	$(SBCL) --noinform --no-userinit --no-sysinit --non-interactive \
	  --eval '(require :asdf)' \
	  --eval '(push (truename "./") asdf:*central-registry*)' \
	  --eval '(asdf:load-system :agentlisp-test)' --eval '(agentlisp-test:run-all)'

test-go:
	$(GO) test -race ./...

test-e2e: build
	@if test -d tests/e2e; then $(GO) test -race -v ./tests/e2e/...; fi

test-install:
	@if test -f tests/test_install_skills.sh; then ./tests/test_install_skills.sh; fi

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
	@for link in "$(ASDF_LINK)" "$(QL_LINK)"; do \
	  if test -L "$$link" && test "$$(readlink -f "$$link")" = "$(CURDIR)"; then unlink "$$link"; fi; \
	done
	@if test -f "$(BINDIR)/agentlisp"; then unlink "$(BINDIR)/agentlisp"; fi
	./install-skills.sh --uninstall

clean:
	$(RM) ./agentlisp
