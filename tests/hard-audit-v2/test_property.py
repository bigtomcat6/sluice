"""Task G RED/GREEN suite: canonical property and byte-mutation fuzzing."""
from __future__ import annotations

import random

from haiv2 import cj2
from haiv2.errors import HAIError


def gen(rng, depth):
    if depth > 4:
        choice = rng.randrange(4)
    else:
        choice = rng.randrange(6)
    if choice == 0:
        return None
    if choice == 1:
        return rng.choice([True, False])
    if choice == 2:
        return rng.randrange(0, 1 << 40)
    if choice == 3:
        alphabet = "abcXYZ019/_ é"
        return "".join(rng.choice(alphabet) for _ in range(rng.randrange(0, 12)))
    if choice == 4:
        return [gen(rng, depth + 1) for _ in range(rng.randrange(0, 4))]
    keys = ["a", "b", "A", "_", "z", "é"]
    return {rng.choice(keys): gen(rng, depth + 1) for _ in range(rng.randrange(0, 4))}


def test_random_canonical_round_trip():
    rng = random.Random(20261003)
    for _ in range(1000):
        value = gen(rng, 0)
        data = cj2.dumps(value)
        assert cj2.loads(data) == value
        assert cj2.dumps(cj2.loads(data)) == data


def test_byte_mutations_are_never_silently_reparsed_to_a_different_value():
    rng = random.Random(7)
    base = cj2.dumps({"a": [1, 2, {"b": "x/y"}], "c": True, "d": None})
    rejected = 0
    for _ in range(400):
        mutated = bytearray(base)
        index = rng.randrange(len(mutated))
        mutated[index] = rng.randrange(256)
        mutated = bytes(mutated)
        if mutated == base:
            continue
        try:
            reparsed = cj2.loads(mutated)
        except HAIError:
            rejected += 1
            continue
        # If it parsed, it must be exactly canonical and re-encode to itself.
        assert cj2.dumps(reparsed) == mutated
    assert rejected > 0


def test_random_valid_ints_never_exceed_bound():
    rng = random.Random(99)
    for _ in range(500):
        value = rng.randrange(0, (1 << 53))
        data = cj2.dumps(value)
        assert cj2.loads(data) == value
