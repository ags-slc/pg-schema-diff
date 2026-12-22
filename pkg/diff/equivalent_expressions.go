package diff

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"github.com/ags-slc/pg-schema-diff/internal/schema"
	"github.com/ags-slc/pg-schema-diff/pkg/tempdb"
)

// expressionPair is an expression of a check constraint or policy that is written differently in the current and target
// schemas.
type expressionPair struct {
	// table is the target schema's table.
	table           schema.Table
	current, target string
}

// withCurrentEquivalentExpressions returns a copy of targetSchema in which every check constraint and policy expression
// that differs from currentSchema only in how Postgres deparsed it is written as it is in currentSchema.
//
// Postgres does not always deparse an expression the way it deparsed the expression's own deparsed form. An IN list on a
// varchar column, for example, deparses as an array cast to text[] when created from the IN list, and as an array of
// casts when created from that output. So the same expression is written differently in two databases if one was created
// from the other's deparsed schema, e.g., by an earlier plan.
//
// Whether two expressions are the same is left to Postgres: both are created on the same empty table in a temporary
// database, and they are equivalent if they then deparse identically. One that cannot be created there, e.g., because it
// queries a view, is left as it is and so is treated as changed.
func withCurrentEquivalentExpressions(ctx context.Context, currentSchema, targetSchema schema.Schema, options *planOptions) (schema.Schema, error) {
	pairs := differingExpressions(currentSchema, targetSchema)
	if len(pairs) == 0 || options.tempDbFactory == nil {
		return targetSchema, nil
	}
	areEquivalent, err := findEquivalentExpressions(ctx, targetSchema, pairs, options)
	if err != nil {
		return schema.Schema{}, err
	}
	return replaceEquivalentExpressions(currentSchema, targetSchema, areEquivalent), nil
}

// withMigratedEquivalentExpressions is withCurrentEquivalentExpressions for plan validation, where migratedSchema is the
// schema of migratedDb. It creates the expressions in migratedDb itself. Everything they can reference exists there, so
// it can also compare an expression that queries a view.
func withMigratedEquivalentExpressions(ctx context.Context, migratedDb *sql.DB, migratedSchema, targetSchema schema.Schema) (schema.Schema, error) {
	pairs := differingExpressions(migratedSchema, targetSchema)
	if len(pairs) == 0 {
		return targetSchema, nil
	}
	conn, err := migratedDb.Conn(ctx)
	if err != nil {
		return schema.Schema{}, fmt.Errorf("getting connection to migrated database: %w", err)
	}
	defer conn.Close()
	areEquivalent, err := deparseIdentically(ctx, conn, pairs)
	if err != nil {
		return schema.Schema{}, err
	}
	return replaceEquivalentExpressions(migratedSchema, targetSchema, areEquivalent), nil
}

// replaceEquivalentExpressions returns a copy of targetSchema with every equivalent expression written as it is in
// currentSchema. areEquivalent has an entry for each of differingExpressions(currentSchema, targetSchema).
func replaceEquivalentExpressions(currentSchema, targetSchema schema.Schema, areEquivalent []bool) schema.Schema {
	// Ask for every pair in the order differingExpressions found them.
	i := 0
	return mapExpressionPairs(currentSchema, targetSchema, func(p expressionPair) string {
		isEquivalent := areEquivalent[i]
		i++
		if isEquivalent {
			return p.current
		}
		return p.target
	})
}

func differingExpressions(currentSchema, targetSchema schema.Schema) []expressionPair {
	var pairs []expressionPair
	mapExpressionPairs(currentSchema, targetSchema, func(p expressionPair) string {
		pairs = append(pairs, p)
		return p.target
	})
	return pairs
}

// mapExpressionPairs returns a copy of targetSchema in which every check constraint and policy expression that differs
// from currentSchema is replaced by the result of f. It skips expressions that reference a column whose type or collation
// changes, since the same text can then mean something else.
func mapExpressionPairs(currentSchema, targetSchema schema.Schema, f func(expressionPair) string) schema.Schema {
	currentTablesByName := buildSchemaObjByNameMap(currentSchema.Tables)
	return mapTables(targetSchema, func(t schema.Table) schema.Table {
		currentTable, ok := currentTablesByName[t.GetName()]
		if !ok {
			return t
		}
		currentColumnsByName := buildSchemaObjByNameMap(currentTable.Columns)
		referencesRetypedColumn := func(columns []string) bool {
			return slices.ContainsFunc(t.Columns, func(c schema.Column) bool {
				current, ok := currentColumnsByName[c.Name]
				return ok && slices.Contains(columns, c.Name) && (current.Type != c.Type || current.Collation != c.Collation)
			})
		}
		mapExpression := func(current, target string) string {
			if current == target || current == "" || target == "" {
				return target
			}
			return f(expressionPair{table: t, current: current, target: target})
		}

		currentChecksByName := buildSchemaObjByNameMap(currentTable.CheckConstraints)
		t.CheckConstraints = slices.Clone(t.CheckConstraints)
		for i, con := range t.CheckConstraints {
			if current, ok := currentChecksByName[con.Name]; ok && !referencesRetypedColumn(con.KeyColumns) {
				t.CheckConstraints[i].Expression = mapExpression(current.Expression, con.Expression)
			}
		}
		currentPoliciesByName := buildSchemaObjByNameMap(currentTable.Policies)
		t.Policies = slices.Clone(t.Policies)
		for i, policy := range t.Policies {
			if current, ok := currentPoliciesByName[policy.EscapedName]; ok && !referencesRetypedColumn(policy.Columns) {
				t.Policies[i].UsingExpression = mapExpression(current.UsingExpression, policy.UsingExpression)
				t.Policies[i].CheckExpression = mapExpression(current.CheckExpression, policy.CheckExpression)
			}
		}
		return t
	})
}

// findEquivalentExpressions reports, for each pair, whether Postgres deparses both of its expressions identically.
func findEquivalentExpressions(ctx context.Context, targetSchema schema.Schema, pairs []expressionPair, options *planOptions) ([]bool, error) {
	tempDb, err := options.tempDbFactory.Create(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating temp database: %w", err)
	}
	defer func(closer tempdb.ContextualCloser) {
		if err := closer.Close(ctx); err != nil {
			options.logger.Errorf("an error occurred while dropping the temp database: %s", err)
		}
	}(tempDb.ContextualCloser)
	setMaxConnectionsIfNotSet(tempDb.ConnPool, tempDbMaxConnections)

	if err := setSchemaForEmptyDatabase(ctx, tempDb, expressionTestSchema(targetSchema), options); err != nil {
		options.logger.Warnf("could not test whether differing expressions are equivalent, so treating them as changed: %s", err)
		return make([]bool, len(pairs)), nil
	}

	conn, err := tempDb.ConnPool.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting connection to temp database: %w", err)
	}
	defer conn.Close()
	// A function's body can reference objects that are not in this database. Only its signature matters here.
	if _, err := conn.ExecContext(ctx, "SET check_function_bodies = off"); err != nil {
		return nil, fmt.Errorf("disabling function body checks: %w", err)
	}
	for _, function := range targetSchema.Functions {
		// An expression that needs a function that could not be created fails below.
		_, _ = conn.ExecContext(ctx, function.FunctionDef)
	}
	return deparseIdentically(ctx, conn, pairs)
}

// deparseIdentically reports, for each pair, whether Postgres deparses both of its expressions identically once they are
// created on the pair's table, which must exist.
func deparseIdentically(ctx context.Context, conn *sql.Conn, pairs []expressionPair) ([]bool, error) {
	areEquivalent := make([]bool, len(pairs))
	for i, p := range pairs {
		current, ok := deparse(ctx, conn, p.table, p.current)
		if !ok {
			continue
		}
		target, ok := deparse(ctx, conn, p.table, p.target)
		areEquivalent[i] = ok && current == target
	}
	return areEquivalent, ctx.Err()
}

// expressionTestSchema returns the parts of targetSchema needed to create its expressions: its tables, reduced to plain
// tables with the same columns, and the types those can use. It has every table because a policy can query others.
func expressionTestSchema(targetSchema schema.Schema) schema.Schema {
	s := schema.Schema{
		NamedSchemas: targetSchema.NamedSchemas,
		Extensions:   targetSchema.Extensions,
		Enums:        targetSchema.Enums,
	}
	for _, table := range targetSchema.Tables {
		t := schema.Table{SchemaQualifiedName: table.SchemaQualifiedName, ReplicaIdentity: schema.ReplicaIdentityDefault}
		for _, c := range table.Columns {
			t.Columns = append(t.Columns, schema.Column{Name: c.Name, Type: c.Type, Collation: c.Collation, IsNullable: true})
		}
		s.Tables = append(s.Tables, t)
	}
	return s
}

// deparse returns how Postgres deparses the expression once it is created on the table. A policy is used for check
// constraints too, since it accepts every expression that a check constraint does. ok is false if the expression cannot
// be created.
func deparse(ctx context.Context, conn *sql.Conn, table schema.Table, expression string) (_ string, ok bool) {
	const policyName = "pgschemadiff_expression"
	tableName := table.GetFQEscapedName()
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("CREATE POLICY %s ON %s USING (%s)", policyName, tableName, expression)); err != nil {
		return "", false
	}
	var deparsed string
	err := conn.QueryRowContext(ctx,
		"SELECT pg_catalog.pg_get_expr(polqual, polrelid) FROM pg_catalog.pg_policy WHERE polname = $1 AND polrelid = $2::regclass",
		policyName, tableName,
	).Scan(&deparsed)
	if _, dropErr := conn.ExecContext(ctx, fmt.Sprintf("DROP POLICY %s ON %s", policyName, tableName)); err != nil || dropErr != nil {
		return "", false
	}
	return deparsed, true
}
