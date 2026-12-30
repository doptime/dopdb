package dopdb

import (
	"strings"
	"sync"
)

// Perm is a bitmask of the data commands a collection exposes over HTTP.
// It mirrors doptime/redisdb's HttpOn(<flags>) model: a collection declares
// WHICH commands the client may call, in one place, at definition time —
// registration and authorization together, no per-command Grant bookkeeping.
type Perm uint64

// One bit per command in the closed vocabulary (see commands.go).
const (
	HGet Perm = 1 << iota
	HSet
	HSetNX
	HDel
	Del
	HExists
	HGetAll
	HKeys
	HVals
	HLen
	HIncrBy
	HIncrByFloat
	HMSet
	HMGet
	Count
	Find
	FindOne
	Watch
	HScan
	HScanNoValues
	HRandField
	StrGet
	StrSet
	StrSetAll
	StrGetAll
	StrDel
	SAdd
	SRem
	SMembers
	SIsMember
	SCard
	LPush
	RPush
	LPop
	RPop
	LRange
	LLen
	LIndex
	LSet
	LRem
	LTrim
	LInsertBefore
	LInsertAfter
	ZAdd
	ZRem
	ZScore
	ZCard
	ZCount
	ZIncrBy
	ZRange
	ZRevRange
	ZRangeByScore
	ZRevRangeByScore
	ZRank
	ZRevRank
	ZPopMin
	ZPopMax
	ZRemRangeByRank
	ZRemRangeByScore
	// SQL is appended, never inserted: the bit values are persisted by
	// Permissions.SaveJSON, so renumbering would silently re-grant commands.
	SQL
)

// Convenience groups.
const (
	// ReadOnly = every non-mutating command.
	ReadOnly Perm = HGet | HExists | HGetAll | HKeys | HVals | HLen | HMGet | Count | Find | FindOne | Watch | SQL | HScan | HScanNoValues | HRandField | StrGet | StrGetAll | SMembers | SIsMember | SCard | LRange | LLen | LIndex | ZScore | ZCard | ZCount | ZRange | ZRevRange | ZRangeByScore | ZRevRangeByScore | ZRank | ZRevRank
	// Writes = every mutating command.
	Writes Perm = HSet | HSetNX | HDel | Del | HIncrBy | HIncrByFloat | HMSet | StrSet | StrSetAll | StrDel | SAdd | SRem | LPush | RPush | LPop | RPop | LSet | LRem | LTrim | LInsertBefore | LInsertAfter | ZAdd | ZRem | ZIncrBy | ZPopMin | ZPopMax | ZRemRangeByRank | ZRemRangeByScore
	// All = everything. This is the HttpOn() debug default.
	All Perm = ReadOnly | Writes
	// HashAll is a doptime-compatible alias for All.
	HashAll = All
)

var (
	httpPerms   = map[string]Perm{}
	httpPermsMu sync.RWMutex
)

func setHTTPPerm(coll string, p Perm) {
	httpPermsMu.Lock()
	httpPerms[coll] = p
	httpPermsMu.Unlock()
}

// HTTPPerm returns the Perm bitmask declared for a collection (and whether it
// was registered via HttpOn at all).
func HTTPPerm(coll string) (Perm, bool) {
	httpPermsMu.RLock()
	defer httpPermsMu.RUnlock()
	p, ok := httpPerms[coll]
	return p, ok
}

// HttpAllowed reports whether command cmd is permitted on collection coll, per
// the bitmask declared by HttpOn. A collection never registered via HttpOn, or
// a command outside the closed vocabulary, is denied. The HTTP gate calls this.
func HttpAllowed(cmd, coll string) bool {
	p, ok := HTTPPerm(coll)
	if !ok {
		return false
	}
	c, ok := LookupCommand(cmd)
	return ok && p&c.Bit != 0
}

// SetHttpPerm lets an agent (or runtime) overwrite a collection's exposed
// command set AFTER registration — e.g. tighten the HttpOn() debug default to
//
//	dopdb.SetHttpPerm("notes", dopdb.HGet|dopdb.HGetAll|dopdb.HSet|dopdb.HDel)
//
// Passing no perms denies everything for that collection.
func SetHttpPerm(coll string, perms ...Perm) {
	var p Perm
	for _, x := range perms {
		p |= x
	}
	setHTTPPerm(coll, p)
}

// HttpPermNames renders a Perm bitmask as the command names it grants —
// handy for an audit agent introspecting what a collection currently exposes.
func HttpPermNames(p Perm) []string {
	var out []string
	for _, c := range commands {
		if p&c.Bit != 0 {
			out = append(out, strings.ToLower(c.Name))
		}
	}
	return out
}

// permsFrom folds the variadic HttpOn perms into one bitmask, with the debug
// default (everything on) when none are given.
func permsFrom(perms []Perm) Perm {
	if len(perms) == 0 {
		return All
	}
	var p Perm
	for _, x := range perms {
		p |= x
	}
	return p
}
