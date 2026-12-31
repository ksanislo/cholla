package discovery

import (
	"encoding/json"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/domain"
)

// installedQuery asks a Saguaro for all the models it could load. An older one ignores it.
const installedQuery = "installed"

// askInstalled adds the question to the URL of a Saguaro's model list.
func askInstalled(endpoint *domain.Endpoint, listURL string) string {
	if endpoint.LoadedModelsFormat != domain.LoadedModelsSaguaro {
		return listURL
	}
	parsed, err := url.Parse(listURL)
	if err != nil {
		return listURL
	}
	query := parsed.Query()
	query.Set(installedQuery, "1")
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// learnInstalled keeps what a Saguaro's list says about its models. One without any "loaded"
// comes from an older version, which lists only what it runs.
func learnInstalled(endpoint *domain.Endpoint, body []byte) {
	if endpoint.LoadedModelsFormat != domain.LoadedModelsSaguaro {
		return
	}
	endpoint.Availability.SetInstalled(parseInstalled(body))
}

// paramCount is a number of parameters, sent as a count or as text such as "35B". Anything
// else counts as not sent, since a label must not cost the rest of the answer.
type paramCount string

func (p *paramCount) UnmarshalJSON(data []byte) error {
	value := gjson.ParseBytes(data)
	if value.Type == gjson.String {
		*p = paramCount(strings.TrimSpace(value.Str))
		return nil
	}
	count := value.Num // 0 for anything but a number
	if count < 1 {
		return nil
	}
	for _, unit := range []struct {
		name string
		size float64
	}{{"B", 1e9}, {"M", 1e6}} {
		if count >= unit.size {
			*p = paramCount(strconv.FormatFloat(math.Round(count/unit.size*10)/10, 'f', -1, 64) + unit.name)
			return nil
		}
	}
	*p = paramCount(strconv.FormatFloat(count, 'f', 0, 64))
	return nil
}

func parseInstalled(body []byte) []domain.InstalledModel {
	var listing struct {
		Data []struct {
			Loaded  *bool      `json:"loaded"`
			Images  *bool      `json:"images"`
			ID      string     `json:"id"`
			Quant   string     `json:"quant"`
			Params  paramCount `json:"params"`
			LoadS   float64    `json:"load_s"`
			Size    float64    `json:"size_bytes"`
			Length  int64      `json:"context_length"`
			Advised int64      `json:"context_advised"`
			Slots   int64      `json:"slots"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &listing) != nil {
		return nil
	}
	var models []domain.InstalledModel
	for i := range listing.Data {
		entry := &listing.Data[i]
		if entry.Loaded == nil || entry.ID == "" {
			continue
		}
		model := domain.InstalledModel{
			Name: entry.ID, Loaded: *entry.Loaded, Images: entry.Images, Quant: entry.Quant,
			Params: string(entry.Params), Size: int64(max(0, entry.Size)),
			Context: max(0, entry.Advised), Slots: max(0, entry.Slots),
			LoadTime: time.Duration(max(0, entry.LoadS) * float64(time.Second)),
		}
		if model.Context == 0 {
			model.Context, model.Unproven = max(0, entry.Length), true
		}
		models = append(models, model)
	}
	return models
}
