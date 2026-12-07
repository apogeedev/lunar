package opencode

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestModelPillsCarryEnabledVariants(t *testing.T) {
	var p Provider
	if err := json.Unmarshal([]byte(`{"id":"acme","name":"Acme","models":{
		"a":{"id":"a","release_date":"2","variants":{"max":{},"zeta":{},"low":{"reasoningEffort":"low"},"high":{"disabled":true},"none":{}}},
		"b":{"id":"b","release_date":"1","variants":{}}}}`), &p); err != nil {
		t.Fatal(err)
	}
	pills := BuildModels([]Provider{p}, []string{"acme"}).Groups[0].Models
	if !slices.Equal(pills[0].Efforts, []string{"none", "low", "max", "zeta"}) || pills[1].Efforts != nil {
		t.Errorf("efforts %+v", pills)
	}
}
