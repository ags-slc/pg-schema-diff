package diff

import (
	"context"
	"fmt"
	"testing"

	"github.com/ags-slc/pg-schema-diff/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingLogger struct {
	warnings []string
}

func (*recordingLogger) Errorf(string, ...any) {}

func (l *recordingLogger) Warnf(msg string, args ...any) {
	l.warnings = append(l.warnings, fmt.Sprintf(msg, args...))
}

func TestGenerateWarnsAboutPartitionPrivilegeChanges(t *testing.T) {
	selectGrant := schema.TablePrivilege{Grantee: "app_user", Privilege: "SELECT"}
	insertGrant := schema.TablePrivilege{Grantee: "app_user", Privilege: "INSERT"}
	partitionedTable := schema.Table{
		SchemaQualifiedName: schema.SchemaQualifiedName{SchemaName: "public", EscapedName: `"foobar"`},
		Columns:             []schema.Column{{Name: "id", Type: "integer"}},
		PartitionKeyDef:     "LIST (id)",
	}
	partition := func(n int, privileges ...schema.TablePrivilege) schema.Table {
		return schema.Table{
			SchemaQualifiedName: schema.SchemaQualifiedName{SchemaName: "public", EscapedName: fmt.Sprintf(`"foobar_%d"`, n)},
			Columns:             partitionedTable.Columns,
			ParentTable:         &partitionedTable.SchemaQualifiedName,
			ForValues:           fmt.Sprintf("FOR VALUES IN (%d)", n),
			ReplicaIdentity:     schema.ReplicaIdentityDefault,
			Privileges:          privileges,
		}
	}
	partitions := func(count int, privileges ...schema.TablePrivilege) []schema.Table {
		var tables []schema.Table
		for n := 1; n <= count; n++ {
			tables = append(tables, partition(n, privileges...))
		}
		return tables
	}

	for _, tc := range []struct {
		name            string
		old             []schema.Table
		new             []schema.Table
		warningContains string
	}{
		{
			name: "same privileges in a different order",
			old:  []schema.Table{partition(1, selectGrant, insertGrant)},
			new:  []schema.Table{partition(1, insertGrant, selectGrant)},
		},
		{
			name:            "revoked in the target",
			old:             []schema.Table{partition(1, selectGrant)},
			new:             []schema.Table{partition(1)},
			warningContains: `1 partition(s) keep the privileges they have now, although the target schema declares different ones: "public"."foobar_1"`,
		},
		{
			name:            "declared on a new partition",
			new:             []schema.Table{partition(1, selectGrant)},
			warningContains: `"public"."foobar_1"`,
		},
		{
			name:            "many partitions are summarized in one warning",
			old:             partitions(8, selectGrant),
			new:             partitions(8),
			warningContains: `"public"."foobar_5", and 3 more`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := &recordingLogger{}
			deps := schemaSourcePlanDeps{logger: logger}
			_, err := Generate(context.Background(),
				fakeSchemaSource{t: t, expectedDeps: deps, schema: schema.Schema{Tables: append([]schema.Table{partitionedTable}, tc.old...)}},
				fakeSchemaSource{t: t, expectedDeps: deps, schema: schema.Schema{Tables: append([]schema.Table{partitionedTable}, tc.new...)}},
				WithDoNotValidatePlan(), WithLogger(logger),
			)
			require.NoError(t, err)
			if tc.warningContains == "" {
				assert.Empty(t, logger.warnings)
				return
			}
			require.Len(t, logger.warnings, 1)
			assert.Contains(t, logger.warnings[0], tc.warningContains)
		})
	}
}
