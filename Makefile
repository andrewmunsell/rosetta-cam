.PHONY: media test load

export PATH := $(CURDIR)/native/media:$(PATH)
export ROSETTA_MEDIA_TEST := 1

media:
	$(MAKE) -C native/media

test:
	$(MAKE) -C native/media test
	go vet ./...
	go test -race -count=1 ./...

load: media
	ROSETTA_MEDIA_LOAD=1 go test -count=1 -v -run '^TestMediaLoad$$' ./internal/media
