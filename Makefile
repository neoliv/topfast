# topfast — Go build and legacy C test helper.

GO ?= go
CC ?= gcc
CFLAGS ?= -O2 -g -Wall -Wextra

.PHONY: all topfast nlstats test vet clean

all: topfast

topfast: $(wildcard *.go) nlstats.c go.mod
	$(GO) build -trimpath -o topfast .

# Build the standalone NO_GO C helper used for manual netlink experiments.
nlstats: nlstats.c
	$(CC) -D NO_GO $(CFLAGS) -pthread -o nlstats nlstats.c

test:
	$(GO) test -race ./...
	$(CC) -D NO_GO $(CFLAGS) -Werror -pthread -fsyntax-only nlstats.c

vet:
	$(GO) vet ./...

clean:
	rm -f topfast nlstats
