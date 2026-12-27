# ZAP module for hanzo/kv
# Build: make
# Load: MODULE LOAD ./zap.so [PORT 9653]

CC ?= gcc
CFLAGS = -fPIC -O2 -std=c11 -Wall -Wextra -Wframe-larger-than=8192 -I../../src
LDFLAGS = -shared -lpthread

.PHONY: all test bench clean

all: zap.so

zap.so: zap_module.c zap_protocol.h
	$(CC) $(CFLAGS) -o $@ zap_module.c $(LDFLAGS)

test: zap_module_test.c zap_module.c zap_protocol.h
	$(CC) $(CFLAGS) -o zap_module_test zap_module_test.c -lpthread
	./zap_module_test
	rm -f zap_module_test

bench: zap_bench.c zap_module.c zap_protocol.h
	$(CC) $(CFLAGS) -o zap_bench zap_bench.c -lpthread
	./zap_bench
	rm -f zap_bench

clean:
	rm -f zap.so zap_module_test zap_bench
