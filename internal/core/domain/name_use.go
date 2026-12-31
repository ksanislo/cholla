package domain

// NameUse is what a name means at this Olla, which decides how far a peer may use it too.
type NameUse int

const (
	// NameUnused has no meaning here.
	NameUnused NameUse = iota
	// NameDefined is a task, alias or level. Whatever a peer calls that is something else.
	NameDefined
	// NameListed is an alias that lists a model of its own name.
	NameListed
	// NameRanked is a model of the ranking.
	NameRanked
	// NamePattern fits an alias that ends in *, which stands for all but the models here.
	NamePattern
)
