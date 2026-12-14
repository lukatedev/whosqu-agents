package config

type catalogAutotagFile struct {
	Enabled bool `yaml:"enabled"`
}

// CatalogAutotag is the opt-in automatic tagging of catalog images by a model.
// The zero value is disabled (fail closed): no image ever reaches a model unless
// the owner enables it in agent.yaml.
type CatalogAutotag struct {
	Enabled bool
}

func buildCatalogAutotag(f *catalogAutotagFile) CatalogAutotag {
	if f == nil {
		return CatalogAutotag{}
	}
	return CatalogAutotag{Enabled: f.Enabled}
}
