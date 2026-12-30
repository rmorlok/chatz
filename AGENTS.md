# AGENTS.md

This file provides guidance to coding agents when working with code in this repository.

## Project Overview

Chatz is an open-source chat application for demonstrating the embedded iPaaS and 
tool platform [AuthProxy](https://github.com/rmorlok/authproxy) with Go agents.

## Documentation

## Code comments

- **Bias toward more explanatory comments when creating or changing code.**
  Help readers understand intent and behavior without tracing the implementation.
- Add doc comments to functions and methods, including unexported helpers,
  explaining what they do. Describe important inputs, results, side effects,
  error behavior, and assumptions when relevant.
- Document structs and other substantive types with the logical concept they
  represent, their role in the system, and important invariants. Comment fields
  whose meaning, units, ownership, or lifecycle need explanation.
- Use inline comments to explain non-obvious decisions, constraints, and
  algorithms. Keep comments concise and substantive rather than restating
  individual statements.
- When creating or changing tests, add short, usually one-line comments at
  meaningful steps explaining the setup, actions, and expected outcomes. Readers
  should be able to follow the scenario without reading the assertions directly.
  Group related assertions under a shared comment, and explain each transition
  in multi-step lifecycle or concurrency tests.
- Update comments alongside behavior changes. Follow the language's doc-comment
  conventions, including starting Go doc comments with the declared name.

### Working with pull requests

- **Open PRs; do not merge them.** Cut a pull request for completed changes, but never merge a PR unless the user's prompt explicitly instructs you to do so.
- **Respond to PR review comments after addressing them.** When you push a change that resolves a review comment, reply on the original comment thread describing what changed (link to the commit if useful). Don't leave the reviewer guessing whether their feedback landed.
- **Include screenshots in the PR description for UI changes.**  UI changes should embed before/after (or empty/populated/edge-case) screenshots inline in the PR description so reviewers don't have to spin up a dev server to see what changed.