/*
Copyright 2026 Dan Molik.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package audit

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Tables the resolver reads names from, shared by Gitea and Forgejo.
const (
	userTable = "user"
	repoTable = "repository"
	// userTypeOrganization is user.type for an organization.
	userTypeOrganization = 1
)

// nameCache resolves IDs to names. It learns from the user and repository
// rows the feed decodes, so a deleted row's name is still known, and asks
// the database for the rest. Names are as of now, not as of the change:
// a rename's own event carries both names in its row.
type nameCache struct {
	ctx    context.Context
	conn   *pgx.Conn
	users  map[int64]EntityRef
	repos  map[int64]EntityRef
	byName map[string]namedUser
}

// namedUser is a user found by name, and whether it is a site admin.
type namedUser struct {
	ref   EntityRef
	admin bool
}

func newNameCache(ctx context.Context, conn *pgx.Conn) *nameCache {
	return &nameCache{ctx: ctx, conn: conn, users: map[int64]EntityRef{}, repos: map[int64]EntityRef{},
		byName: map[string]namedUser{}}
}

// learn records the names a change shows.
func (n *nameCache) learn(c *Change) {
	r := c.Row()
	id := r.Int("id")
	if id == 0 {
		return
	}
	switch c.Table {
	case userTable:
		ref := userRef(id, r.Str("name"), r.Int("type"))
		n.users[id] = ref
		if c.Old != nil {
			delete(n.byName, strings.ToLower(c.Old.Str("name")))
		}
		if c.Op == OpDelete {
			delete(n.byName, strings.ToLower(ref.Name))
		} else {
			n.byName[strings.ToLower(ref.Name)] = namedUser{ref: ref, admin: r.Bool("is_admin")}
		}
	case repoTable:
		n.repos[id] = EntityRef{Type: TypeRepository, ID: id, Name: r.Str("owner_name") + "/" + r.Str("name")}
	}
}

func userRef(id int64, name string, typ int64) EntityRef {
	t := TypeUser
	if typ == userTypeOrganization {
		t = TypeOrganization
	}
	return EntityRef{Type: t, ID: id, Name: name}
}

func (n *nameCache) User(id int64) EntityRef {
	if id <= 0 {
		return EntityRef{Type: TypeSystem}
	}
	if ref, ok := n.users[id]; ok {
		return ref
	}
	ref := EntityRef{Type: TypeUser, ID: id}
	if n.conn != nil {
		var name string
		var typ int64
		ctx, cancel := context.WithTimeout(n.ctx, 5*time.Second)
		defer cancel()
		if err := n.conn.QueryRow(ctx, `SELECT name, type FROM "user" WHERE id = $1`, id).Scan(&name, &typ); err == nil {
			ref = userRef(id, name, typ)
			n.users[id] = ref
		}
	}
	return ref
}

func (n *nameCache) Repo(id int64) EntityRef {
	if id <= 0 {
		return EntityRef{Type: TypeSystem}
	}
	if ref, ok := n.repos[id]; ok {
		return ref
	}
	ref := EntityRef{Type: TypeRepository, ID: id}
	if n.conn != nil {
		var owner, name string
		ctx, cancel := context.WithTimeout(n.ctx, 5*time.Second)
		defer cancel()
		if err := n.conn.QueryRow(ctx, `SELECT owner_name, name FROM repository WHERE id = $1`, id).Scan(&owner, &name); err == nil {
			ref.Name = owner + "/" + name
			n.repos[id] = ref
		}
	}
	return ref
}

// UserByName finds a user by name, with whether it is a site admin.
func (n *nameCache) UserByName(name string) (EntityRef, bool, bool) {
	key := strings.ToLower(name)
	if u, ok := n.byName[key]; ok {
		return u.ref, u.admin, true
	}
	if n.conn == nil || name == "" {
		return EntityRef{}, false, false
	}
	var id, typ int64
	var admin bool
	ctx, cancel := context.WithTimeout(n.ctx, 5*time.Second)
	defer cancel()
	if err := n.conn.QueryRow(ctx, `SELECT id, name, type, is_admin FROM "user" WHERE lower_name = $1`, key).
		Scan(&id, &name, &typ, &admin); err != nil {
		return EntityRef{}, false, false
	}
	u := namedUser{ref: userRef(id, name, typ), admin: admin}
	n.byName[key] = u
	n.users[id] = u.ref
	return u.ref, u.admin, true
}
