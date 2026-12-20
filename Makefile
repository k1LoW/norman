PKG = github.com/k1LoW/norman
COMMIT = $(shell git rev-parse --short HEAD)

BUILD_LDFLAGS = "-s -w -X $(PKG)/version.Revision=$(COMMIT)"

default: test

ci: depsdev test

test:
	go test ./... -coverprofile=coverage.out -covermode=count -count=1 -timeout 30m

build:
	go build -ldflags=$(BUILD_LDFLAGS) -trimpath -o norman .

install:
	go install -ldflags=$(BUILD_LDFLAGS) -trimpath

lint:
	golangci-lint run ./...
	go vet -vettool=`which gostyle` -gostyle.config=$(PWD)/.gostyle.yml ./...

depsdev:
	go install github.com/k1LoW/gostyle@latest

credits:
	go install github.com/Songmu/gocredits/cmd/gocredits@v1.0.0
	gocredits . > CREDITS
	cat _EXTRA_CREDITS >> CREDITS

prerelease_for_tagpr:
	$(MAKE) credits
	git add CHANGELOG.md CREDITS go.mod go.sum

.PHONY: default ci test build install lint depsdev credits prerelease_for_tagpr
