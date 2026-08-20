PLUGIN := cursor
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

# Every non-test source, not just main.go: a rule that names one file ships a
# stale library the moment you edit any of the others.
SRC := $(filter-out %_test.go,$(wildcard *.go)) go.mod go.sum

$(BIN)/$(PLUGIN).$(EXT): $(SRC)
	@mkdir -p $(BIN)
	CGO_ENABLED=1 go build -buildmode=c-shared -o $@ .
	@rm -f $(BIN)/$(PLUGIN).h

vet:
	go vet ./...

clean:
	rm -rf $(BIN)
