package runtimes

import (
	"slices"
	"testing"
)

func TestModelEffortLevels(t *testing.T) {
	models, err := parseModelsResponse(`{"type":"control_response","response":{"subtype":"success","request_id":"models","response":{"models":[` +
		`{"value":"a","displayName":"A","supportsEffort":true,"supportedEffortLevels":["low","max"]},` +
		`{"value":"b","displayName":"B"},` +
		`{"value":"c","displayName":"C","supportsEffort":false,"supportedEffortLevels":["low"]}]}}}`)
	if err != nil || len(models) != 3 {
		t.Fatalf("%+v %v", models, err)
	}
	if !slices.Equal(models[0].SupportedEffortLevels, []string{"low", "max"}) ||
		models[1].SupportedEffortLevels != nil || models[2].SupportedEffortLevels != nil {
		t.Errorf("efforts %+v", models)
	}
}
