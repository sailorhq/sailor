// sailor
// Copyright (C) 2025 SailorHQ and Ashish Shekar (codekidX)

// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.

// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.
package mongostore

import (
	"context"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type Privilege struct {
	Database   string   `bson:"db"`
	Collection string   `bson:"collection"`
	Cluster    bool     `bson:"cluster"`
	Actions    []string `bson:"actions"`
}

type PrivilegeReport struct {
	Users []string
	// Privileges holds only the grants that apply to the target database,
	// plus cluster-wide grants, which apply everywhere.
	Privileges []Privilege
	// CanCreateIndex reports whether createIndex is granted on the target
	// database, either directly or cluster-wide.
	CanCreateIndex bool
}

// ConnectionPrivileges reports which user this connection authenticated as
// and what it may do on db, read from the server's own connectionStatus.
func ConnectionPrivileges(ctx context.Context, db *mongo.Database) (PrivilegeReport, error) {
	var status struct {
		AuthInfo struct {
			AuthenticatedUsers []struct {
				User string `bson:"user"`
				DB   string `bson:"db"`
			} `bson:"authenticatedUsers"`
			AuthenticatedUserPrivileges []struct {
				Resource Privilege `bson:"resource"`
				Actions  []string  `bson:"actions"`
			} `bson:"authenticatedUserPrivileges"`
		} `bson:"authInfo"`
	}

	err := db.RunCommand(ctx, bson.D{
		{Key: "connectionStatus", Value: 1},
		{Key: "showPrivileges", Value: true},
	}).Decode(&status)
	if err != nil {
		return PrivilegeReport{}, err
	}

	var report PrivilegeReport
	for _, u := range status.AuthInfo.AuthenticatedUsers {
		report.Users = append(report.Users, u.User+"@"+u.DB)
	}
	for _, p := range status.AuthInfo.AuthenticatedUserPrivileges {
		res := p.Resource
		if !res.Cluster && res.Database != db.Name() {
			continue
		}
		res.Actions = p.Actions
		report.Privileges = append(report.Privileges, res)
		if containsString(p.Actions, "createIndex") {
			report.CanCreateIndex = true
		}
	}
	return report, nil
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
