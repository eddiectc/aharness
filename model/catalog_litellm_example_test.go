package model_test

import (
	"fmt"

	"github.com/eddiectc/aharness/model"
)

func ExampleNewLiteLLMModelInfoSource() {
	source, err := model.NewLiteLLMModelInfoSource(model.LiteLLMModelInfoOptions{
		URL:       "https://gateway.example/model/info",
		StateDir:  "/var/lib/example-host",
		UserAgent: "example-host/1",
	})
	// The host calls source.Load(ctx, "gateway") when it needs the catalog.
	fmt.Println(source != nil, err)
	// Output: true <nil>
}
