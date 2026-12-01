BINARY           := devstats-tracker
GO               ?= go
PREFIX           ?= $(HOME)/.local
BIN_DIR          ?= $(PREFIX)/bin
SYSTEMD_USER_DIR ?= $(HOME)/.config/systemd/user
CONFIG_DIR       ?= $(HOME)/.config/devstats-tracker
SERVICE          := devstats-tracker.service

.PHONY: all build test vet fmt install uninstall enable disable clean

all: build

build:
	$(GO) build -trimpath -o $(BINARY) .

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	$(GO) fmt ./...

install: build
	install -d "$(BIN_DIR)" "$(SYSTEMD_USER_DIR)"
	install -m 0755 $(BINARY) "$(BIN_DIR)/$(BINARY)"
	sed -e 's|@BINDIR@|$(BIN_DIR)|g' \
		dist/$(SERVICE).in > "$(SYSTEMD_USER_DIR)/$(SERVICE)"
	systemctl --user daemon-reload
	@echo
	@echo "Installed $(BIN_DIR)/$(BINARY)"
	@echo "Unit:      $(SYSTEMD_USER_DIR)/$(SERVICE)"
	@echo "Config:    $(CONFIG_DIR)/config.yaml"
	@echo "           example: mkdir -p $(CONFIG_DIR) && cp dist/config.example.yaml $(CONFIG_DIR)/config.yaml"
	@echo "           restart: systemctl --user restart $(SERVICE)"
	@echo
	@echo "Enable and start with:"
	@echo "  systemctl --user enable --now $(SERVICE)"

uninstall:
	-systemctl --user disable --now $(SERVICE)
	rm -f "$(BIN_DIR)/$(BINARY)" "$(SYSTEMD_USER_DIR)/$(SERVICE)"
	-systemctl --user daemon-reload
	@echo "Uninstalled. $(CONFIG_DIR) was left untouched."

enable:
	systemctl --user daemon-reload
	systemctl --user enable --now $(SERVICE)

disable:
	-systemctl --user disable --now $(SERVICE)

clean:
	rm -f $(BINARY)
