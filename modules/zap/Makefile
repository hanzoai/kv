# Native Pure-PQ mTLS 1.3 binary ZAP module for hanzo/kv
# Build: make
# Load:  kv-server --loadmodule /usr/lib/kv/modules/zap.so [PORT 9653] [TLS_CA ...] [TLS_CERT ...] [TLS_KEY ...]

CC ?= gcc
OPENSSL_CFLAGS := $(shell pkg-config --cflags openssl 2>/dev/null)
OPENSSL_LIBS := $(shell pkg-config --libs openssl 2>/dev/null)
ifeq ($(strip $(OPENSSL_LIBS)),)
OPENSSL_LIBS := -lssl -lcrypto
endif

CFLAGS = -fPIC -O2 -std=c11 -Wall -Wextra -Wframe-larger-than=8192 -I../../src $(OPENSSL_CFLAGS)
LDFLAGS = -shared -lpthread $(OPENSSL_LIBS)

.PHONY: all test clean

all: zap.so

zap.so: zap_module.c zap_protocol.h ../../src/valkeymodule.h
	$(CC) $(CFLAGS) -o $@ zap_module.c $(LDFLAGS)

test: zap_module_test.c zap_module.c zap_protocol.h
	$(CC) $(CFLAGS) -o zap_module_test zap_module_test.c -lpthread $(OPENSSL_LIBS)
	./zap_module_test
	rm -f zap_module_test

clean:
	rm -f zap.so zap_module_test zap_bench
