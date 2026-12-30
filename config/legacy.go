package config

import (
	"fmt"

	"go.yaml.in/yaml/v4"
)

// Decode the original v1 spelling only at the YAML boundary. The decoder
// resolves aliases and << merges before we group settings, so overriding
// one old field cannot discard other inherited settings. Inline pointers
// distinguish absent fields from explicit zero values.
type v1Camera struct {
	camera   `yaml:",inline"`
	FlatEufy *eufyCamera `yaml:",inline"`
	FlatSim  *simCamera  `yaml:",inline"`
}

type v1Recorder struct {
	recorder    `yaml:",inline"`
	FlatSim     *simRecorder     `yaml:",inline"`
	FlatCapture *captureRecorder `yaml:",inline"`
}

func decodeV1(tree *yaml.Node, doc *document) error {
	var input struct {
		document  `yaml:",inline"`
		Cameras   map[string]v1Camera   `yaml:"cameras"`
		Recorders map[string]v1Recorder `yaml:"recorders"`
	}
	if err := tree.Load(&input, yaml.WithKnownFields(), yaml.WithUniqueKeys()); err != nil {
		return err
	}
	*doc = input.document
	doc.Cameras = make(map[string]camera, len(input.Cameras))
	for id, c := range input.Cameras {
		if !mergeBranch(&c.Eufy, c.FlatEufy) || !mergeBranch(&c.Sim, c.FlatSim) {
			return fmt.Errorf("cameras.%s: cannot mix flat and nested adapter settings", id)
		}
		doc.Cameras[id] = c.camera
	}
	doc.Recorders = make(map[string]recorder, len(input.Recorders))
	for id, r := range input.Recorders {
		if !mergeBranch(&r.Sim, r.FlatSim) || !mergeBranch(&r.Capture, r.FlatCapture) {
			return fmt.Errorf("recorders.%s: cannot mix flat and nested adapter settings", id)
		}
		doc.Recorders[id] = r.recorder
	}
	return nil
}

func mergeBranch[T any](branch **T, flat *T) bool {
	if flat == nil {
		return true
	}
	if *branch != nil {
		return false
	}
	*branch = flat
	return true
}
