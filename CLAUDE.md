# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Code Quality Standards

The authoritative reference for coding quality, review process, and PR expectations is
**[docs/coding_standards.md](docs/coding_standards.md)**. Read it before writing or reviewing code.

Key principles (see the full doc for details and rationale):

- **Strong typing**: All functions have type hints. No `Any`, no bare generics. Avoid `Optional` -- initialize objects even if empty.
- **Docstrings**: Every public function has a complete docstring (summary, args, returns, raises). Docstrings must match actual current behavior.
- **Encapsulation**: Never access private members (`_`-prefixed) of other classes. Minimize public interfaces.
- **Interface design**: No ambiguous return values. No boolean parameters (use enums or split functions). Document schemas for dict/container params.
- **Testing**: New features and bug fixes require tests. Tests verify the public interface, not implementation details.
- **No `assert` for validation**: Use `if/raise ValueError` for runtime checks.
- **PR scope**: Keep PRs small and focused. Break large changes into multiple PRs.

For the quick-reference checklist and build/test/lint commands, see **[AGENTS.md](AGENTS.md)**.

