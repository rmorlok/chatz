# Chatz

Chatz is an invite-only chat application for demonstrating [AuthProxy](https://github.com/rmorlok/authproxy) with Go agents. The first demo pairs resumable chat with the hosted connector Marketplace. Users can connect services. The agent has no access to those connections.

## Design

These documents describe the proposed system. The application and deployment artifacts have yet to be implemented.

1. [Architecture and authentication](docs/design/01-architecture.md) covers trust boundaries, local development, the EKS deployment and what ships in the first demo.
2. [Conversations and streaming](docs/design/02-conversations.md) defines the PostgreSQL model, branching, controls, event delivery and recovery after disconnects.
3. [Agent execution](docs/design/03-agent-execution.md) describes the Temporal conversation workflow, model calls, task scheduling, approvals and recovery.
