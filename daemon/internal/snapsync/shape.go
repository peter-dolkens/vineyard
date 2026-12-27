package snapsync

// toWire turns a snapshot tree as model.Snapshot marshals it into the shape sent on the wire;
// fromWire reverses it exactly.
func toWire(legacy any) (any, error) { return legacy, nil }

func fromWire(wire any) (any, error) { return wire, nil }
