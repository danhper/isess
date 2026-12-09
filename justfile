# List available recipes
default:
    @just --list

# Build the isess binary
build:
    go build -o isess ./cmd/isess

# Install isess into GOPATH/bin
install:
    go install ./cmd/isess

# Run all tests
test *args:
    go test {{args}} ./...

# Run tests with the race detector
test-race *args:
    go test -race {{args}} ./...

# Run go vet
vet:
    go vet ./...

# Format Go source files
fmt:
    gofmt -w .

# Run vet, tests, and build
check: vet test build

# Run isess with arguments (e.g. `just run status`)
run *args:
    go run ./cmd/isess {{args}}

# Remove build artifacts
clean:
    rm -f isess
