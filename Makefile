.PHONY: build run clean

BINARY=firmware-updater
GO=go

build:
	$(GO) build -o $(BINARY) .

run: build
	./$(BINARY)

clean:
	rm -f $(BINARY)
