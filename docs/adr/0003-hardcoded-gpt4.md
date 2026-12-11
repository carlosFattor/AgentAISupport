# ADR-0003: Hardcoded OpenAI GPT-4 (No LLM Abstraction)

**Date:** 2026-12-04  
**Status:** Superseded by [ADR-0007](./0007-llm-provider-agnostic.md)

## Context

Large language models are central to the agent's reasoning (hypothesis formulation, correlating anomalies, generating recommendations). Multiple LLM providers exist:

- OpenAI (GPT-4, GPT-4-turbo)
- Anthropic (Claude 3)
- Google (Gemini)
- Open-source (Llama, Mistral)

We could:

1. **Hardcode one provider (OpenAI GPT-4)**
2. **Abstract LLM provider** (strategy pattern, pluggable backends)

## Decision

**Hardcode OpenAI GPT-4 for V1.** No abstraction layer.

Backend calls OpenAI API directly; all prompts, token budgets, and reasoning assume GPT-4's capabilities.

## Rationale

- **Speed to market:** Abstraction adds 2–3 weeks of design, testing, and interface stabilization.
- **Proven capability:** GPT-4 is known to handle complex diagnostic reasoning. Guarantees quality in V1.
- **Operational simplicity:** One API key, one integration, straightforward error handling.
- **Cost control:** GPT-4 pricing is stable; no need to compare multi-provider pricing in V1.

## Consequences

- **Vendor lock-in:** Switching LLM providers requires code changes (not config changes).
- **Cost implications:** If OpenAI prices increase or availability issues occur, we're stuck for V1.
- **Capability ceiling:** Locked to GPT-4's context window (8K or 128K tokens depending on variant). Limits investigation scope if more data is needed.

## Alternatives Rejected

- **LLM abstraction (Strategy pattern):** Adds interface design, mock testing, provider-specific error handling. Premature abstraction; likely not needed if OpenAI works well.
- **Multi-provider support:** Requires comparative testing, fallback logic (which provider to use?), cost tracking per provider. Overkill for V1.

## Revisit & Migration Path (V2+)

If any of these trigger, revisit:

- **Cost spike:** OpenAI pricing becomes prohibitive; Claude or Gemini is cheaper
- **Capability gap:** GPT-4 fails at a diagnostic task that another model excels at
- **Availability issues:** OpenAI API frequent downtime; need failover provider
- **User requests:** Strong demand from customers using Anthropic or Google directly

Migration path:
1. Identify the abstraction (LLMClient interface: `query(system_prompt, user_prompt, temperature, max_tokens) → response`)
2. Implement adapters for new providers
3. Add provider selection config (env var or feature flag)
4. Test cross-provider consistency on a few investigations
5. Release in V2

For V1, operational simplicity trumps architectural flexibility.

