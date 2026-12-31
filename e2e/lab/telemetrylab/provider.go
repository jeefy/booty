package telemetrylab

import (
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"
)

// OTLPEndpoint is exporters.otlp.endpoint of a collector config.
func OTLPEndpoint(config string) (string, error) {
	var c struct {
		Exporters struct {
			OTLP struct {
				Endpoint string `yaml:"endpoint"`
			} `yaml:"otlp"`
		} `yaml:"exporters"`
	}
	if err := yaml.Unmarshal([]byte(config), &c); err != nil {
		return "", fmt.Errorf("collector config: %w", err)
	}
	if c.Exporters.OTLP.Endpoint == "" {
		return "", errors.New("collector config: no exporters.otlp.endpoint")
	}
	return c.Exporters.OTLP.Endpoint, nil
}
