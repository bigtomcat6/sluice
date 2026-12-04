#ifndef SLUICE_JSONSTRICT_H
#define SLUICE_JSONSTRICT_H

/*
 * Experimental C ABI for the strict JSON duplicate-key scan.
 *
 * The caller owns the input buffer. The scan never retains the pointer, never
 * writes into the buffer, and never returns input-derived text. Result codes
 * are fixed; callers must not use them to quote the input.
 */

#include <stddef.h>
#include <stdint.h>

#define SLUICE_JSONSTRICT_ABI_VERSION 1

enum sluice_jsonstrict_result {
  SLUICE_JSONSTRICT_OK = 0,
  SLUICE_JSONSTRICT_DUPLICATE_KEY = 1,
  SLUICE_JSONSTRICT_TOO_DEEP = 2,
  SLUICE_JSONSTRICT_TOO_LARGE = 3,
  SLUICE_JSONSTRICT_TRAILING_VALUE = 4,
  SLUICE_JSONSTRICT_SYNTAX = 5
};

uint32_t sluice_jsonstrict_abi_version(void);
/*
 * max_depth is clamped to the scanner's hard limit of 64; smaller caller
 * limits are preserved. max_members and max_tokens are used as supplied.
 */
uint32_t sluice_jsonstrict_check(const uint8_t *raw, size_t len, size_t max_depth,
                                 size_t max_members, size_t max_tokens);
void sluice_jsonstrict_noop(void);

/*
 * Rust-only allocation counters. They measure the Rust global allocator, which
 * is separate from Go's heap and therefore absent from `go test -benchmem`.
 * Reset and read are intended for a single-threaded benchmark loop.
 */
void sluice_jsonstrict_alloc_reset(void);
size_t sluice_jsonstrict_alloc_total(void);
size_t sluice_jsonstrict_alloc_peak(void);

#endif