package discovery

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

func TestParseInstalled(t *testing.T) {
	assert.Nil(t, parseInstalled([]byte(saguaroModels), 0), "an older version")
	assert.Nil(t, parseInstalled([]byte(`<html>`), 0))
	got := parseInstalled([]byte(`{"object":"list","data":[
		{"id":"A","loaded":true,"context_length":1000,"context_advised":800,"slots":4,"images":true,"quant":"q4","load_s":61.5,"new":{}},
		{"id":"B","loaded":false,"context_length":2000,"params":" 7B ","size_bytes":4000},
		{"id":"C","loaded":false,"params":1530000000},{"id":"D","loaded":false,"params":{"odd":1}}]}`), 0)
	assert.Equal(t, []domain.InstalledModel{
		{Name: "A", Loaded: true, Context: 800, Slots: 4, Images: new(true), Quant: "q4", LoadTime: 61500 * time.Millisecond},
		{Name: "B", Context: 2000, Unproven: true, Params: "7B", Size: 4000},
		{Name: "C", Params: "1.5B", Unproven: true}, {Name: "D", Unproven: true},
	}, got)
}

func TestAskInstalled(t *testing.T) {
	saguaro := &domain.Endpoint{LoadedModelsFormat: domain.LoadedModelsSaguaro}
	assert.Equal(t, "http://h/v1/models?installed=1&x=y", askInstalled(saguaro, "http://h/v1/models?x=y"))
	assert.Equal(t, "http://h/v1/models", askInstalled(&domain.Endpoint{}, "http://h/v1/models"))
}

func TestCapacityReport_Additions(t *testing.T) {
	capacity, err := parseCapacity(200, []byte(`{"format":1,"state":"ready","quant":"q4","images":false,"idle_s":90,"queued":3}`))
	require.NoError(t, err)
	now := time.Now()
	report := capacity.report(now)
	assert.Equal(t, now.Add(-90*time.Second), report.idleSince)
	assert.EqualValues(t, 3, report.queued)
	assert.Equal(t, domain.ModelTraits{Images: new(false), Quant: "q4"}, report.traits)
}
