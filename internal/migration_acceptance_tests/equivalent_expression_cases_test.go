package migration_acceptance_tests

import (
	"testing"

	"github.com/ags-slc/pg-schema-diff/pkg/diff"
)

// How Postgres deparses foo IN ('x', 'y') on a varchar column when it is created from the IN list. Creating a check
// constraint or policy from this expression deparses differently, as a schema dumped from a database would.
const deparsedInList = `(foo)::text = ANY ((ARRAY['x'::character varying, 'y'::character varying])::text[])`

const partitionedByBar = `
            CREATE TABLE foobar(
                foo VARCHAR(255),
                bar INT
            ) PARTITION BY LIST (bar);
            CREATE TABLE foobar_1 PARTITION OF foobar FOR VALUES IN (1);
`

var equivalentExpressionCases = []acceptanceTestCase{
	{
		name:  "Partition check constraint and policy declared as Postgres deparses them",
		roles: []string{"app_user"},
		oldSchemaDDL: []string{partitionedByBar + `
            ALTER TABLE foobar_1 ADD CONSTRAINT foobar_1_check CHECK (foo IN ('x', 'y'));
            CREATE POLICY foobar_1_policy ON foobar_1 TO app_user USING (foo IN ('x', 'y')) WITH CHECK (foo IN ('x', 'y'));
			`},
		newSchemaDDL: []string{partitionedByBar + `
            ALTER TABLE foobar_1 ADD CONSTRAINT foobar_1_check CHECK (` + deparsedInList + `);
            CREATE POLICY foobar_1_policy ON foobar_1 TO app_user USING (` + deparsedInList + `) WITH CHECK (` + deparsedInList + `);
			`},
		expectedDBSchemaDDL: []string{partitionedByBar + `
            ALTER TABLE foobar_1 ADD CONSTRAINT foobar_1_check CHECK (foo IN ('x', 'y'));
            CREATE POLICY foobar_1_policy ON foobar_1 TO app_user USING (foo IN ('x', 'y')) WITH CHECK (foo IN ('x', 'y'));
			`},
		expectEmptyPlan: true,
	},
	{
		name: "Partition check constraint with a changed IN list errors",
		oldSchemaDDL: []string{partitionedByBar + `
            ALTER TABLE foobar_1 ADD CONSTRAINT foobar_1_check CHECK (foo IN ('x', 'z'));
			`},
		newSchemaDDL: []string{partitionedByBar + `
            ALTER TABLE foobar_1 ADD CONSTRAINT foobar_1_check CHECK (` + deparsedInList + `);
			`},
		expectedPlanErrorIs:       diff.ErrNotImplemented,
		expectedPlanErrorContains: "changing check constraints on a partition (foobar_1_check)",
	},
	{
		name: "Partition policy with a changed IN list errors",
		oldSchemaDDL: []string{partitionedByBar + `
            CREATE POLICY foobar_1_policy ON foobar_1 USING (foo IN ('x', 'z'));
			`},
		newSchemaDDL: []string{partitionedByBar + `
            CREATE POLICY foobar_1_policy ON foobar_1 USING (` + deparsedInList + `);
			`},
		expectedPlanErrorIs:       diff.ErrNotImplemented,
		expectedPlanErrorContains: "changing policies on a partition",
	},
	{
		name: "Database created from deparsed expressions, schema declares the IN lists, unrelated column added",
		oldSchemaDDL: []string{`
            CREATE TABLE foobar(foo VARCHAR(255));
            ALTER TABLE foobar ADD CONSTRAINT foobar_check CHECK (` + deparsedInList + `);
            CREATE POLICY foobar_policy ON foobar USING (` + deparsedInList + `);
			`},
		newSchemaDDL: []string{`
            CREATE TABLE foobar(foo VARCHAR(255), bar INT);
            ALTER TABLE foobar ADD CONSTRAINT foobar_check CHECK (foo IN ('x', 'y'));
            CREATE POLICY foobar_policy ON foobar USING (foo IN ('x', 'y'));
			`},
		expectedDBSchemaDDL: []string{`
            CREATE TABLE foobar(foo VARCHAR(255), bar INT);
            ALTER TABLE foobar ADD CONSTRAINT foobar_check CHECK (` + deparsedInList + `);
            CREATE POLICY foobar_policy ON foobar USING (` + deparsedInList + `);
			`},
		expectedPlanDDL: []string{`ALTER TABLE "public"."foobar" ADD COLUMN "bar" integer`},
	},
	{
		name: "Equivalent expressions that use an enum, a function and another schema",
		// Validation cannot rebuild this schema: it creates the function or policy before the table it queries.
		planOpts: []diff.PlanOpt{diff.WithDoNotValidatePlan()},
		oldSchemaDDL: []string{`
            CREATE SCHEMA app;
            CREATE TYPE app.color AS ENUM ('red', 'green');
            CREATE TABLE app.other(id INT);
            CREATE FUNCTION app.allowed() RETURNS BIGINT LANGUAGE SQL STABLE AS 'SELECT count(*) FROM app.other';
            CREATE TABLE app.foobar(foo VARCHAR(255), color app.color);
            CREATE POLICY foobar_policy ON app.foobar USING (foo IN ('x', 'y') AND color = 'red' AND app.allowed() > 0);
			`},
		newSchemaDDL: []string{`
            CREATE SCHEMA app;
            CREATE TYPE app.color AS ENUM ('red', 'green');
            CREATE TABLE app.other(id INT);
            CREATE FUNCTION app.allowed() RETURNS BIGINT LANGUAGE SQL STABLE AS 'SELECT count(*) FROM app.other';
            CREATE TABLE app.foobar(foo VARCHAR(255), color app.color);
            CREATE POLICY foobar_policy ON app.foobar USING (` + deparsedInList + ` AND color = 'red'::app.color AND app.allowed() > 0);
			`},
		expectedDBSchemaDDL: []string{`
            CREATE SCHEMA app;
            CREATE TYPE app.color AS ENUM ('red', 'green');
            CREATE TABLE app.other(id INT);
            CREATE FUNCTION app.allowed() RETURNS BIGINT LANGUAGE SQL STABLE AS 'SELECT count(*) FROM app.other';
            CREATE TABLE app.foobar(foo VARCHAR(255), color app.color);
            CREATE POLICY foobar_policy ON app.foobar USING (foo IN ('x', 'y') AND color = 'red' AND app.allowed() > 0);
			`},
		expectEmptyPlan: true,
	},
	{
		// The expression that queries another table cannot be compared, which must not stop the other from being
		// compared.
		name: "Expression that cannot be compared does not affect the others",
		// Validation cannot rebuild this schema: it creates the function or policy before the table it queries.
		planOpts: []diff.PlanOpt{diff.WithDoNotValidatePlan()},
		oldSchemaDDL: []string{`
            CREATE TABLE other(id INT);
            CREATE TABLE foobar(foo VARCHAR(255), id INT);
            CREATE POLICY a_policy ON foobar USING (id > 1);
            CREATE POLICY b_policy ON foobar USING (foo IN ('x', 'y'));
			`},
		newSchemaDDL: []string{`
            CREATE TABLE other(id INT);
            CREATE TABLE foobar(foo VARCHAR(255), id INT);
            CREATE POLICY a_policy ON foobar USING (id IN (SELECT o.id FROM other o));
            CREATE POLICY b_policy ON foobar USING (` + deparsedInList + `);
			`},
		expectedDBSchemaDDL: []string{`
            CREATE TABLE other(id INT);
            CREATE TABLE foobar(foo VARCHAR(255), id INT);
            CREATE POLICY a_policy ON foobar USING (id IN (SELECT o.id FROM other o));
            CREATE POLICY b_policy ON foobar USING (foo IN ('x', 'y'));
			`},
		expectedHazardTypes: []diff.MigrationHazardType{diff.MigrationHazardTypeAuthzUpdate},
	},
	{
		name: "Unchanged partition policy with an IN list that queries another table",
		oldSchemaDDL: []string{
			`
            CREATE TABLE other(id INT, kind VARCHAR(20));
            CREATE TABLE foobar(id INT, foo VARCHAR(255)) PARTITION BY RANGE (id);
            CREATE TABLE foobar_1 PARTITION OF foobar FOR VALUES FROM (0) TO (10);
            CREATE POLICY foobar_1_policy ON foobar_1 USING (foo IN ('x', 'y') AND id IN (SELECT o.id FROM other o));
			`,
		},
		newSchemaDDL: []string{
			`
            CREATE TABLE other(id INT, kind VARCHAR(20));
            CREATE TABLE unrelated(id INT);
            CREATE TABLE foobar(id INT, foo VARCHAR(255)) PARTITION BY RANGE (id);
            CREATE TABLE foobar_1 PARTITION OF foobar FOR VALUES FROM (0) TO (10);
            CREATE POLICY foobar_1_policy ON foobar_1 USING (foo IN ('x', 'y') AND id IN (SELECT o.id FROM other o));
			`,
		},
	},
	{
		name: "Unchanged partition policy with an IN list inside a query of another table",
		oldSchemaDDL: []string{
			`
            CREATE TABLE other(id INT, kind VARCHAR(20));
            CREATE TABLE foobar(id INT, foo VARCHAR(255)) PARTITION BY RANGE (id);
            CREATE TABLE foobar_1 PARTITION OF foobar FOR VALUES FROM (0) TO (10);
            CREATE POLICY foobar_1_policy ON foobar_1 USING (EXISTS (SELECT 1 FROM other o WHERE o.id = foobar_1.id AND o.kind IN ('x', 'y')));
			`,
		},
		newSchemaDDL: []string{
			`
            CREATE TABLE other(id INT, kind VARCHAR(20));
            CREATE TABLE unrelated(id INT);
            CREATE TABLE foobar(id INT, foo VARCHAR(255)) PARTITION BY RANGE (id);
            CREATE TABLE foobar_1 PARTITION OF foobar FOR VALUES FROM (0) TO (10);
            CREATE POLICY foobar_1_policy ON foobar_1 USING (EXISTS (SELECT 1 FROM other o WHERE o.id = foobar_1.id AND o.kind IN ('x', 'y')));
			`,
		},
	},
	{
		name: "Unchanged partition policy with an IN list that queries a view",
		oldSchemaDDL: []string{
			`
            CREATE TABLE other(id INT, kind VARCHAR(20));
            CREATE VIEW other_ids AS SELECT id FROM other;
            CREATE TABLE foobar(id INT, foo VARCHAR(255)) PARTITION BY RANGE (id);
            CREATE TABLE foobar_1 PARTITION OF foobar FOR VALUES FROM (0) TO (10);
            CREATE POLICY foobar_1_policy ON foobar_1 USING (foo IN ('x', 'y') AND id IN (SELECT v.id FROM other_ids v));
			`,
		},
		newSchemaDDL: []string{
			`
            CREATE TABLE other(id INT, kind VARCHAR(20));
            CREATE VIEW other_ids AS SELECT id FROM other;
            CREATE TABLE unrelated(id INT);
            CREATE TABLE foobar(id INT, foo VARCHAR(255)) PARTITION BY RANGE (id);
            CREATE TABLE foobar_1 PARTITION OF foobar FOR VALUES FROM (0) TO (10);
            CREATE POLICY foobar_1_policy ON foobar_1 USING (foo IN ('x', 'y') AND id IN (SELECT v.id FROM other_ids v));
			`,
		},
	},
	{
		name: "Adding a policy with an IN list that queries another table",
		oldSchemaDDL: []string{
			`
            CREATE TABLE a_other(id INT);
            CREATE TABLE foobar(id INT, foo VARCHAR(255));
			`,
		},
		newSchemaDDL: []string{
			`
            CREATE TABLE a_other(id INT);
            CREATE TABLE foobar(id INT, foo VARCHAR(255));
            CREATE POLICY foobar_policy ON foobar USING (foo IN ('x', 'y') AND id IN (SELECT o.id FROM a_other o));
			`,
		},
		expectedDBSchemaDDL: []string{
			`
            CREATE TABLE a_other(id INT);
            CREATE TABLE foobar(id INT, foo VARCHAR(255));
            CREATE POLICY foobar_policy ON foobar USING (` + deparsedInList + ` AND id IN (SELECT o.id FROM a_other o));
			`,
		},
		expectedHazardTypes: []diff.MigrationHazardType{
			diff.MigrationHazardTypeAuthzUpdate,
		},
	},
	{
		name: "Policy that queries another table and is only deparsed differently",
		oldSchemaDDL: []string{
			`
            CREATE TABLE a_other(id INT);
            CREATE TABLE foobar(id INT, foo VARCHAR(255));
            CREATE POLICY foobar_policy ON foobar USING (` + deparsedInList + ` AND id IN (SELECT o.id FROM a_other o));
			`,
		},
		newSchemaDDL: []string{
			`
            CREATE TABLE a_other(id INT);
            CREATE TABLE foobar(id INT, foo VARCHAR(255));
            CREATE POLICY foobar_policy ON foobar USING (foo IN ('x', 'y') AND id IN (SELECT o.id FROM a_other o));
			`,
		},
		expectedDBSchemaDDL: []string{
			`
            CREATE TABLE a_other(id INT);
            CREATE TABLE foobar(id INT, foo VARCHAR(255));
            CREATE POLICY foobar_policy ON foobar USING (` + deparsedInList + ` AND id IN (SELECT o.id FROM a_other o));
			`,
		},
		expectEmptyPlan: true,
	},
}

func TestEquivalentExpressionCases(t *testing.T) {
	runTestCases(t, equivalentExpressionCases)
}
