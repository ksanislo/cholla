package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateQuality(t *testing.T) {
	tiers := []QualityTier{{Name: "best", Models: []string{"Large"}}, {Name: "chat", Models: []string{"small", "tiny:1b"}}}
	tests := []struct {
		name    string
		tiers   []QualityTier
		quality QualityConfig
		wantErr string
	}{
		{name: "nothing configured"},
		{name: "default policy", tiers: tiers},
		{name: "marker", tiers: tiers, quality: QualityConfig{Degrade: "marker"}},
		{name: "reject", tiers: tiers, quality: QualityConfig{Degrade: "reject"}},
		{name: "fallback", tiers: tiers, quality: QualityConfig{Degrade: "fallback", FallbackModel: "small"}},
		{name: "unknown policy", tiers: tiers, quality: QualityConfig{Degrade: "Reject"}, wantErr: "quality.degrade"},
		{name: "fallback without a model", tiers: tiers, quality: QualityConfig{Degrade: "fallback"}, wantErr: "fallback_model is required"},
		{name: "fallback to a class", tiers: tiers, quality: QualityConfig{Degrade: "fallback", FallbackModel: "Min:chat"}, wantErr: "not the class"},
		{name: "empty tier name", tiers: []QualityTier{{Models: []string{"m"}}}, wantErr: "quality_tiers[0]"},
		{name: "padded tier name", tiers: []QualityTier{{Name: " a", Models: []string{"m"}}}, wantErr: "whitespace"},
		{name: "duplicate tier", tiers: append(tiers[:2:2], QualityTier{Name: "Best", Models: []string{"m"}}), wantErr: "duplicate tier name"},
		{name: "tier without models", tiers: []QualityTier{{Name: "a"}}, wantErr: "lists no models"},
		{name: "empty model", tiers: []QualityTier{{Name: "a", Models: []string{" "}}}, wantErr: "empty model name"},
		{name: "model in two tiers", tiers: append(tiers[:2:2], QualityTier{Name: "c", Models: []string{"large"}}), wantErr: "listed twice"},
		{name: "model with its default tag", tiers: append(tiers[:2:2], QualityTier{Name: "c", Models: []string{"Large:latest"}}), wantErr: "listed twice"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.QualityTiers = tt.tiers
			cfg.Quality = tt.quality
			err := cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want an error mentioning %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadQuality(t *testing.T) {
	path := filepath.Join(t.TempDir(), "olla.yaml")
	data := "quality_tiers:\n  - name: agent\n    models: [large]\n  - name: chat\n    models: [small]\nquality:\n  fallback_model: small\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.UnknownKeys) > 0 {
		t.Errorf("unknown keys: %v", cfg.UnknownKeys)
	}
	if len(cfg.QualityTiers) != 2 || cfg.QualityTiers[1].Models[0] != "small" {
		t.Errorf("tiers = %+v", cfg.QualityTiers)
	}
	if cfg.Quality.Degrade != QualityDegradeMarker || cfg.Quality.FallbackModel != "small" {
		t.Errorf("quality = %+v", cfg.Quality)
	}
}
