BINDIR ?= $(HOME)/.local/bin
# PROFILE=<name> installs a second box's commands (rclaude@<name>, ...) and
# link daemon beside the default ones; empty is the default profile.
PROFILE ?=
ifeq ($(PROFILE),)
SUFFIX :=
DIRNAME := remote-agents
LABEL := com.remote-agents.link
else
ifneq ($(shell printf '%s' '$(PROFILE)' | grep -Ex '[a-z0-9][a-z0-9-]*'),$(PROFILE))
$(error invalid PROFILE $(PROFILE): use lower-case letters, digits and -)
endif
SUFFIX := @$(PROFILE)
DIRNAME := remote-agents-$(PROFILE)
LABEL := com.remote-agents.link.$(PROFILE)
endif
LOGDIR ?= $(HOME)/Library/Logs/$(DIRNAME)
PLIST  := bin/$(LABEL).plist

.PHONY: build test lint install plist deploy-box e2e

build:
	go build -o bin/remote-agents ./cmd/remote-agents
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/remote-agents-box ./cmd/remote-agents-box

test:
	go test -race ./...

lint:
	go vet ./... && go vet -tags e2e ./e2e ./cmd/remote-agents && staticcheck ./... && shellcheck box/install.sh box/shpool/build.sh box/bootstrap/*.sh box/bootstrap/host/*.sh box/bootstrap/user/*.sh scripts/deploy-box.sh testdata/fake-claude

# Installs the laptop binary and its rclaude and rcodex entry points. Loads nothing.
# A profile gets its own copy of the binary, so installing one profile leaves
# the binary of every other profile as it is.
install: build plist
	install -d $(BINDIR) $(LOGDIR)
	install -m 0755 bin/remote-agents $(BINDIR)/remote-agents$(SUFFIX)
	ln -sfn remote-agents$(SUFFIX) $(BINDIR)/rclaude$(SUFFIX)
	ln -sfn remote-agents$(SUFFIX) $(BINDIR)/rcodex$(SUFFIX)

plist:
	install -d bin
	sed -e 's|@BINDIR@|$(BINDIR)|g' -e 's|@LOGDIR@|$(LOGDIR)|g' -e 's|@SUFFIX@|$(SUFFIX)|g' -e 's|@LABEL@|$(LABEL)|g' launchd/com.remote-agents.link.plist.in > $(PLIST)
	plutil -lint $(PLIST)

deploy-box:
	@test -n "$(HOST)" || { echo "usage: make deploy-box HOST=<ssh host>"; exit 1; }
	scripts/deploy-box.sh $(HOST) remote-agents

e2e:
	@test -n "$(HOST)" || { echo "usage: make e2e HOST=<ssh host>"; exit 1; }
	RA_E2E_HOST=$(HOST) go test -tags e2e -count=1 -timeout 280s -v ./e2e/
