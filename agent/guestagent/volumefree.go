package guestagent

import "context"

// volume.free: the data volume's free bytes as its filesystem counts them, which is the read a
// host takes every cycle to see a volume filling. It starts no process, so a node that is doing
// nothing pays nothing for being watched. What a writer can still write is less than this by what
// the files tier holds back and what btrfs keeps for itself, and the files tick reports the two
// together (FilesTickReport.Room, Free), so the host turns one into the other.
const verbVolumeFree = "volume.free"

type volumeFreeReply struct {
	Free int64 `json:"free"`
}

// dataFree reads the free bytes of the filesystem mounted at path. A variable, so a test can
// stand in for the mount.
var dataFree = fsFree

// VolumeFree is the data volume's free bytes (volume.free).
func (g *Client) VolumeFree(ctx context.Context) (int64, error) {
	var r volumeFreeReply
	err := g.c.Call(ctx, verbVolumeFree, struct{}{}, &r)
	return r.Free, err
}

// SupportsVolumeFree reports whether the guest answers volume.free.
func (g *Client) SupportsVolumeFree() bool { return g.Supports(verbVolumeFree) }
