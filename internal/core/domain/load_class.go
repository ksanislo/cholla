package domain

// LoadClass says when an endpoint gets new chats: before the others, among them, or behind.
// One word on an endpoint stands in for the numbers of priority and join_at_percent.
type LoadClass string

const (
	// ClassAllFirst takes every new chat while it has a place, whatever the others do.
	ClassAllFirst LoadClass = "all-first"
	// ClassFrontLoaded takes new chats as those after it fill up, one place at a time.
	ClassFrontLoaded LoadClass = "front-loaded"
	// ClassNormal shares new chats with the endpoints of its own class.
	ClassNormal LoadClass = "normal"
	// ClassRearLoaded takes new chats once those before it are half full and more.
	ClassRearLoaded LoadClass = "rear-loaded"
	// ClassAllLast takes a new chat only when every other endpoint is full.
	ClassAllLast LoadClass = "all-last"
)

// Rank orders the classes, the earlier the smaller: a class comes before those after it, and
// after those before it. Anything that is not one of the words is the normal one.
func (c LoadClass) Rank() int {
	switch c {
	case ClassAllFirst:
		return 0
	case ClassFrontLoaded:
		return 1
	case ClassRearLoaded:
		return 3
	case ClassAllLast:
		return 4
	default:
		return 2
	}
}

// Waits reports whether the class opens its places one at a time, and so waits for another
// class to fill before its second and further places are used.
func (c LoadClass) Waits() bool {
	switch c {
	case ClassFrontLoaded, ClassRearLoaded, ClassAllLast:
		return true
	default:
		return false
	}
}

// ParseLoadClass reads the word an endpoint gives. An endpoint that says nothing is the
// normal one, which shares the work as it always has.
func ParseLoadClass(word string) (LoadClass, bool) {
	switch LoadClass(word) {
	case "":
		return ClassNormal, true
	case ClassAllFirst, ClassFrontLoaded, ClassNormal, ClassRearLoaded, ClassAllLast:
		return LoadClass(word), true
	}
	return ClassNormal, false
}

// String names the class. An endpoint that says nothing is the normal one.
func (c LoadClass) String() string {
	if c == "" {
		return string(ClassNormal)
	}
	return string(c)
}
