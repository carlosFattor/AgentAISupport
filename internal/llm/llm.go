// Package llm builds the chat model the platform talks to. Everything else
// sees only Eino's model.BaseChatModel, so changing provider is a matter of
// configuration here: nothing in the investigation depends on which vendor
// answers.
package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cloudwego/eino-ext/components/model/claude"
	"github.com/cloudwego/eino-ext/components/model/gemini"
	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"google.golang.org/genai"
)

// Provider is a vendor of chat models.
type Provider string

const (
	ProviderOpenAI    Provider = "openai"
	ProviderAnthropic Provider = "anthropic"
	ProviderGoogle    Provider = "google"
)

// DefaultProvider is used when none is configured.
const DefaultProvider = ProviderOpenAI

// defaultModels are the models used when the configuration names none. Only
// OpenAI has one: model names of the other vendors change often, so they must
// be chosen.
var defaultModels = map[Provider]string{ProviderOpenAI: "gpt-4"}

const (
	defaultTimeout = 2 * time.Minute
	// claudeMaxTokens is the cap Anthropic requires on every request; the
	// caller's own limit, which is lower, is what applies.
	claudeMaxTokens = 4096
)

// ParseProvider reads a provider name; an empty one means DefaultProvider.
func ParseProvider(s string) (Provider, error) {
	switch p := Provider(strings.ToLower(strings.TrimSpace(s))); p {
	case "":
		return DefaultProvider, nil
	case ProviderOpenAI, ProviderAnthropic, ProviderGoogle:
		return p, nil
	default:
		return "", fmt.Errorf("unknown LLM provider %q: use openai, anthropic or google", s)
	}
}

// Config says which model to talk to and how to authenticate.
type Config struct {
	// Provider defaults to DefaultProvider.
	Provider Provider
	APIKey   string
	// Model is required except for OpenAI, which defaults to gpt-4.
	Model string
	// BaseURL overrides the provider's endpoint: a gateway, a compatible
	// service or, in tests, a fake.
	BaseURL string
	// Timeout bounds one call; defaults to two minutes.
	Timeout time.Duration
}

// New returns the chat model the configuration describes.
func New(ctx context.Context, cfg Config) (model.BaseChatModel, error) {
	if cfg.Provider == "" {
		cfg.Provider = DefaultProvider
	}
	if cfg.APIKey == "" {
		return nil, errors.New("an LLM API key is required")
	}
	if cfg.Model == "" {
		cfg.Model = defaultModels[cfg.Provider]
	}
	if cfg.Model == "" {
		return nil, fmt.Errorf("a model is required for the %s provider", cfg.Provider)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	client := &http.Client{Timeout: cfg.Timeout}
	temperature := float32(0.2)

	switch cfg.Provider {
	case ProviderOpenAI:
		return openai.NewChatModel(ctx, &openai.ChatModelConfig{
			APIKey: cfg.APIKey, Model: cfg.Model, BaseURL: cfg.BaseURL, HTTPClient: client, Temperature: &temperature,
		})
	case ProviderAnthropic:
		c := &claude.Config{
			APIKey: cfg.APIKey, Model: cfg.Model, MaxTokens: claudeMaxTokens, HTTPClient: client, Temperature: &temperature,
		}
		if cfg.BaseURL != "" {
			c.BaseURL = &cfg.BaseURL
		}
		return claude.NewChatModel(ctx, c)
	case ProviderGoogle:
		cli, err := genai.NewClient(ctx, &genai.ClientConfig{
			APIKey: cfg.APIKey, Backend: genai.BackendGeminiAPI, HTTPClient: client,
			HTTPOptions: genai.HTTPOptions{BaseURL: cfg.BaseURL},
		})
		if err != nil {
			return nil, fmt.Errorf("creating the Gemini client: %w", err)
		}
		return gemini.NewChatModel(ctx, &gemini.Config{Client: cli, Model: cfg.Model, Temperature: &temperature})
	}
	return nil, fmt.Errorf("unknown LLM provider %q", cfg.Provider)
}
