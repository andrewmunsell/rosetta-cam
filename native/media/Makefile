CC ?= cc
PKG_CONFIG ?= pkg-config
PACKAGES := libavcodec libavutil libavfilter libswscale
CPPFLAGS += $(shell $(PKG_CONFIG) --cflags $(PACKAGES))
CFLAGS ?= -O2
CFLAGS += -std=c11 -Wall -Wextra -Wpedantic
LDLIBS += $(shell $(PKG_CONFIG) --libs $(PACKAGES))

rosetta-media: worker.c scale.c scale.h
	$(CC) $(CPPFLAGS) $(CFLAGS) $(LDFLAGS) -o $@ worker.c scale.c $(LDLIBS)

.PHONY: clean test
clean:
	rm -f rosetta-media
test: rosetta-media
	python3 test.py
