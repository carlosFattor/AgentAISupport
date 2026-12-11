package llm_test

import (
	"context"
	"testing"

	"github.com/carlosFattor/AgentAISupport/internal/llm"
)

func TestProvidersAreParsedByName(t *testing.T) {
	tests := []struct {
		in      string
		want    llm.Provider
		wantErr bool
	}{
		{"", llm.ProviderOpenAI, false},
		{"OpenAI", llm.ProviderOpenAI, false},
		{" anthropic ", llm.ProviderAnthropic, false},
		{"google", llm.ProviderGoogle, false},
		{"mistral", "", true},
	}
	for _, tc := range tests {
		got, err := llm.ParseProvider(tc.in)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("ParseProvider(%q) = %q, %v, want %q (error %v)", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestAModelNeedsAKeyAndAModelExceptForOpenAI(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		cfg     llm.Config
		wantErr bool
	}{
		{"openai defaults its model", llm.Config{Provider: llm.ProviderOpenAI, APIKey: "k"}, false},
		{"the provider defaults to openai", llm.Config{APIKey: "k"}, false},
		{"anthropic with a model", llm.Config{Provider: llm.ProviderAnthropic, APIKey: "k", Model: "m"}, false},
		{"google with a model", llm.Config{Provider: llm.ProviderGoogle, APIKey: "k", Model: "m"}, false},
		{"anthropic without a model", llm.Config{Provider: llm.ProviderAnthropic, APIKey: "k"}, true},
		{"google without a model", llm.Config{Provider: llm.ProviderGoogle, APIKey: "k"}, true},
		{"no key", llm.Config{Provider: llm.ProviderOpenAI}, true},
		{"unknown provider", llm.Config{Provider: "mistral", APIKey: "k", Model: "m"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := llm.New(ctx, tc.cfg); (err != nil) != tc.wantErr {
				t.Fatalf("New error = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}
