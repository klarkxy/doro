package modules

// Operation is descriptive metadata, never an executable handle or a grant.
// Native adapters must publish only public information visible in this registry.
// Summary is compact. Detail (usage, constraints, schemas) is for on-demand help.
type Operation struct {
	Source   string
	Name     string
	Summary  string
	Keywords []string
	Detail   string
	Status   string
	Priority int
}

// Capability identifies a single operation in a specific visible module.
// IDs are opaque keys for help, not paths or names to pass to require.
type Capability struct {
	ID     string
	Module string
	Operation
}
