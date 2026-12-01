"""Command entry point: python3 -m scripts.rename."""

from .rename import cli


if __name__ == "__main__":
    raise SystemExit(cli())
