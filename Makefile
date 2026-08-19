PLUGIN := cursor-agent
BIN    := bin

UNAME_S := $(shell uname -s)
ifeq ($(OS),Windows_NT)
EXT := dll
else ifeq ($(UNAME_S),Darwin)
EXT := dylib
else
EXT := so
endif

.PHONY: build clean vet

build: $(BIN)/$(PLUGIN).$(EXT)

$(BIN)/$(PLUGIN).$(EXT): main.go go.mod
	@mkdir -p $(BIN)
	CGO_ENABLED=1 go build -buildmode=c-shared -o $@ .
	@rm -f $(BIN)/$(PLUGIN).h

vet:
	go vet ./...

clean:
	rm -rf $(BIN)
