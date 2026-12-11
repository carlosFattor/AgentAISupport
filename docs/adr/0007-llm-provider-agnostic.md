# ADR-0007: LLM Provider Chosen by Configuration

**Date:** 2026-12-11  
**Status:** Accepted. Supersedes [ADR-0003](./0003-hardcoded-gpt4.md).

## Context

ADR-0003 hardcoded OpenAI GPT-4 for V1 and rejected any LLM abstraction, accepting vendor lock-in for speed. Before the investigation workflow shipped, the requirement changed: today the LLM may be OpenAI, but tomorrow it may be a service from Anthropic or Google, and switching must not mean rewriting the investigation.

The cost that ADR-0003 feared (designing and stabilizing an abstraction) is mostly already paid: the investigation workflow is built on Eino, which defines a chat model interface and ships model implementations for OpenAI, Anthropic (Claude) and Google (Gemini), all reporting token usage the same way.

## Decision

**The provider is chosen by configuration. No code outside one package names a vendor.**

- `internal/llm` builds an Eino `model.BaseChatModel` from `LLM_PROVIDER` (`openai` by default, `anthropic` or `google`), `LLM_API_KEY`, `LLM_MODEL` and an optional `LLM_BASE_URL`. It is the only place that imports a vendor package.
- `internal/investigation` sees only the `Analyst` interface, implemented by `ChatModelAnalyst` over any `BaseChatModel`. The prompt and the JSON answer format are the same for every provider.
- OpenAI keeps `gpt-4` as its default model. Anthropic and Google have no default: model names change often, so the operator chooses one.
- There is one provider per deployment. No fallback between providers and no per-investigation choice.

## Consequences

- Moving to another provider is a change of environment variables, with no deployment of new code. Adding a provider Eino already has a model for is one case in `internal/llm`.
- The token budget (50,000, input and output) and the 3,000-token answer cap are provider independent. Token counts come from what each provider reports.
- Prompts are written once. A provider that follows the JSON format less reliably may need tuning; a malformed answer is already retried by the queue and then fails the investigation with a safe reason.
- Each supported vendor SDK is a dependency of the server.
- Tests script the `Analyst` for the workflow, and run the real chat model integration against fakes of each provider's API.

## Alternatives Rejected

- **Keeping the hardcoded GPT-4 (ADR-0003):** no longer matches the requirement.
- **Our own `LLMClient` interface with hand-written adapters (the migration path sketched in ADR-0003):** Eino's interface already does this and is maintained for us.
- **Multi-provider fallback or routing:** more cost and operational complexity than the requirement asks for. Revisit if one provider's availability becomes a problem.
