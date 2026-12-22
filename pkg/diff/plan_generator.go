package diff

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/ags-slc/pg-schema-diff/internal/schema"
	externalschema "github.com/ags-slc/pg-schema-diff/pkg/schema"
	_ "github.com/jackc/pgx/v4/stdlib"
	"github.com/kr/pretty"

	"github.com/ags-slc/pg-schema-diff/pkg/log"
	"github.com/ags-slc/pg-schema-diff/pkg/tempdb"
)

const (
	tempDbMaxConnections = 5
)

var (
	errTempDbFactoryRequired = fmt.Errorf("tempDbFactory is required. include the option WithTempDbFactory")
)

type (
	planOptions struct {
		tempDbFactory             tempdb.Factory
		dataPackNewTables         bool
		ignoreChangesToColOrder   bool
		logger                    log.Logger
		validatePlan              bool
		getSchemaOpts             []schema.GetSchemaOpt
		randReader                io.Reader
		noConcurrentIndexOps      bool
		ignorePartitionPrivileges bool
	}

	PlanOpt func(opts *planOptions)
)

func WithTempDbFactory(factory tempdb.Factory) PlanOpt {
	return func(opts *planOptions) {
		opts.tempDbFactory = factory
	}
}

// WithDataPackNewTables configures the plan generation such that it packs the columns in the new tables to minimize
// padding. It will help minimize the storage used by the tables
func WithDataPackNewTables() PlanOpt {
	return func(opts *planOptions) {
		opts.dataPackNewTables = true
	}
}

// WithRespectColumnOrder configures the plan generation to respect any changes to the ordering of columns in
// existing tables. You will most likely want this disabled, since column ordering changes are common
func WithRespectColumnOrder() PlanOpt {
	return func(opts *planOptions) {
		opts.ignoreChangesToColOrder = false
	}
}

// WithDoNotValidatePlan disables plan validation, where the migration plan is tested against a temporary database
// instance.
func WithDoNotValidatePlan() PlanOpt {
	return func(opts *planOptions) {
		opts.validatePlan = false
	}
}

// WithLogger configures plan generation to use the provided logger instead of the default
func WithLogger(logger log.Logger) PlanOpt {
	return func(opts *planOptions) {
		opts.logger = logger
	}
}

func WithIncludeSchemas(schemas ...string) PlanOpt {
	return func(opts *planOptions) {
		opts.getSchemaOpts = append(opts.getSchemaOpts, schema.WithIncludeSchemas(schemas...))
	}
}

func WithExcludeSchemas(schemas ...string) PlanOpt {
	return func(opts *planOptions) {
		opts.getSchemaOpts = append(opts.getSchemaOpts, schema.WithExcludeSchemas(schemas...))
	}
}

func WithGetSchemaOpts(getSchemaOpts ...externalschema.GetSchemaOpt) PlanOpt {
	return func(opts *planOptions) {
		opts.getSchemaOpts = append(opts.getSchemaOpts, getSchemaOpts...)
	}
}

// WithRandReader seeds the random used to generate random SQL identifiers, e.g., temporary not-null check constraints.
func WithRandReader(randReader io.Reader) PlanOpt {
	return func(opts *planOptions) {
		opts.randReader = randReader
	}
}

// WithNoConcurrentIndexOps disables the use of CONCURRENTLY in CREATE INDEX and DROP INDEX statements.
// This can be useful when you need simpler DDL statements or when working in environments that don't support
// concurrent index operations. Note that disabling concurrent operations may result in longer lock times
// and potential downtime during migrations.
func WithNoConcurrentIndexOps() PlanOpt {
	return func(opts *planOptions) {
		opts.noConcurrentIndexOps = true
	}
}

// WithIgnorePartitionPrivileges leaves the privileges on partitions out of the plan: an existing partition keeps the
// privileges it has, whatever the target schema declares for it, and a new partition is created without any. Use it
// when something other than the schema grants privileges on partitions, e.g., pg_partman's inherit_privileges or
// default privileges, since PostgreSQL does not carry a GRANT on a partitioned table to its partitions.
//
// Without it, a plan that would change the privileges on a partition fails with ErrNotImplemented.
func WithIgnorePartitionPrivileges() PlanOpt {
	return func(opts *planOptions) {
		opts.ignorePartitionPrivileges = true
	}
}

// Generate generates a migration plan to migrate the database to the target schema
//
// Parameters:
// fromSchema:		The target schema to generate the diff for.
// targetSchema:	The (source of the) schema you want to migrate the database to. Use DDLSchemaSource if the new
// schema is encoded in DDL.
// opts: 			Additional options to configure the plan generation
func Generate(
	ctx context.Context,
	fromSchema SchemaSource,
	targetSchema SchemaSource,
	opts ...PlanOpt,
) (Plan, error) {
	planOptions := &planOptions{
		validatePlan:            true,
		ignoreChangesToColOrder: true,
		logger:                  log.SimpleLogger(),
		randReader:              rand.Reader,
	}
	for _, opt := range opts {
		opt(planOptions)
	}

	currentSchema, err := fromSchema.GetSchema(ctx, schemaSourcePlanDeps{
		tempDBFactory: planOptions.tempDbFactory,
		logger:        planOptions.logger,
		getSchemaOpts: planOptions.getSchemaOpts,
	})
	if err != nil {
		return Plan{}, fmt.Errorf("getting current schema: %w", err)
	}
	newSchema, err := targetSchema.GetSchema(ctx, schemaSourcePlanDeps{
		tempDBFactory: planOptions.tempDbFactory,
		logger:        planOptions.logger,
		getSchemaOpts: planOptions.getSchemaOpts,
	})
	if err != nil {
		return Plan{}, fmt.Errorf("getting new schema: %w", err)
	}

	if planOptions.ignorePartitionPrivileges {
		newSchema = withCurrentPartitionPrivileges(currentSchema, newSchema)
	}

	newSchema, err = withCurrentEquivalentExpressions(ctx, currentSchema, newSchema, planOptions)
	if err != nil {
		return Plan{}, fmt.Errorf("comparing check constraint and policy expressions: %w", err)
	}

	statements, err := generateMigrationStatements(currentSchema, newSchema, planOptions)
	if err != nil {
		return Plan{}, fmt.Errorf("generating plan statements: %w", err)
	}

	hash, err := currentSchema.Hash()
	if err != nil {
		return Plan{}, fmt.Errorf("generating current schema hash: %w", err)
	}

	plan := Plan{
		Statements:        statements,
		CurrentSchemaHash: hash,
	}

	if planOptions.validatePlan {
		if planOptions.tempDbFactory == nil {
			return Plan{}, fmt.Errorf("cannot validate plan without a tempDbFactory: %w", errTempDbFactoryRequired)
		}
		if err := assertValidPlan(ctx, planOptions.tempDbFactory, currentSchema, newSchema, plan, planOptions); err != nil {
			return Plan{}, fmt.Errorf("validating migration plan: %w \n%# v", err, pretty.Formatter(plan))
		}
	}

	return plan, nil
}

func generateMigrationStatements(oldSchema, newSchema schema.Schema, planOptions *planOptions) ([]Statement, error) {
	diff, _, err := buildSchemaDiff(oldSchema, newSchema)
	if err != nil {
		return nil, err
	}

	if planOptions.dataPackNewTables {
		// Instead of enabling ignoreChangesToColOrder by default, force the user to enable ignoreChangesToColOrder.
		// This ensures the user knows what's going on behind-the-scenes
		if !planOptions.ignoreChangesToColOrder {
			return nil, fmt.Errorf("cannot data pack new tables without also ignoring changes to column order")
		}
		diff = dataPackNewTables(diff)
	}
	if planOptions.ignoreChangesToColOrder {
		diff = removeChangesToColumnOrdering(diff)
	}

	statements, err := newSchemaSQLGenerator(planOptions.randReader, planOptions).Alter(diff)
	if err != nil {
		return nil, fmt.Errorf("generating migration statements: %w", err)
	}
	return statements, nil
}

func assertValidPlan(ctx context.Context,
	tempDbFactory tempdb.Factory,
	currentSchema, newSchema schema.Schema,
	plan Plan,
	planOptions *planOptions,
) error {
	tempDb, err := tempDbFactory.Create(ctx)
	if err != nil {
		return err
	}
	defer func(closer tempdb.ContextualCloser) {
		if err := closer.Close(ctx); err != nil {
			planOptions.logger.Errorf("an error occurred while dropping the temp database: %s", err)
		}
	}(tempDb.ContextualCloser)
	// Set a max connections if a user has not set one. This is to prevent us from exploding the number of connections
	// on the database.
	setMaxConnectionsIfNotSet(tempDb.ConnPool, tempDbMaxConnections)

	if err := setSchemaForEmptyDatabase(ctx, tempDb, currentSchema, planOptions); err != nil {
		return fmt.Errorf("inserting schema in temporary database: %w", err)
	}
	rebuiltSchema, err := schemaFromTempDb(ctx, tempDb, planOptions)
	if err != nil {
		return fmt.Errorf("fetching schema from temporary database: %w", err)
	}

	if err := executeStatementsIgnoreTimeouts(ctx, tempDb.ConnPool, plan.Statements); err != nil {
		return fmt.Errorf("running migration plan: %w", err)
	}

	migratedSchema, err := schemaFromTempDb(ctx, tempDb, planOptions)
	if err != nil {
		return fmt.Errorf("fetching schema from migrated database: %w", err)
	}

	return assertMigratedSchemaMatchesTarget(
		migratedSchema,
		withRebuiltUntouchedExpressions(currentSchema, rebuiltSchema, newSchema),
		planOptions,
	)
}

func setMaxConnectionsIfNotSet(db *sql.DB, defaultMax int) {
	if db.Stats().MaxOpenConnections <= 0 {
		db.SetMaxOpenConns(defaultMax)
	}
}

func setSchemaForEmptyDatabase(ctx context.Context, emptyDb *tempdb.Database, targetSchema schema.Schema, options *planOptions) error {
	// We can't create invalid indexes. We'll mark them valid in the schema, which should be functionally
	// equivalent for the sake of DDL and other statements.
	//
	// Make a new array, so we don't mutate the underlying array of the original schema. Ideally, we have a clone function
	// in the future
	var validIndexes []schema.Index
	for _, idx := range targetSchema.Indexes {
		idx.IsInvalid = false
		validIndexes = append(validIndexes, idx)
	}
	targetSchema.Indexes = validIndexes

	// An empty database doesn't necessarily have an empty schema, so we should fetch it.
	startingSchema, err := schemaFromTempDb(ctx, emptyDb, options)
	if err != nil {
		return fmt.Errorf("getting schema from empty database: %w", err)
	}

	// Privileges are not validated: the roles they reference might not exist on the temporary database's server.
	targetSchema = clearTablePrivileges(targetSchema)

	// A partition cannot be added with check constraints or policies of its own, so create them once the rest of
	// the schema exists. They must be present: a migration can conflict with them, e.g., by altering the type of a
	// column that a policy references.
	statements, err := generateMigrationStatements(startingSchema, withoutPartitionCheckConstraintsAndPolicies(targetSchema), &planOptions{})
	if err != nil {
		return fmt.Errorf("building schema diff: %w", err)
	}
	partitionStatements, err := partitionCheckConstraintAndPolicyStatements(targetSchema)
	if err != nil {
		return fmt.Errorf("building partition check constraints and policies: %w", err)
	}
	statements = append(statements, partitionStatements...)
	if err := executeStatementsIgnoreTimeouts(ctx, emptyDb.ConnPool, statements); err != nil {
		return fmt.Errorf("executing statements: %w\n%# v", err, pretty.Formatter(statements))
	}
	return nil
}

func schemaFromTempDb(ctx context.Context, db *tempdb.Database, plan *planOptions) (schema.Schema, error) {
	return schema.GetSchema(ctx, db.ConnPool, append(plan.getSchemaOpts, db.ExcludeMetadataOptions...)...)
}

// withCurrentPartitionPrivileges returns a copy of newSchema in which every partition has the privileges its table has
// in oldSchema, or none if the table is new.
func withCurrentPartitionPrivileges(oldSchema, newSchema schema.Schema) schema.Schema {
	oldTablesByName := buildSchemaObjByNameMap(oldSchema.Tables)
	return mapTables(newSchema, func(t schema.Table) schema.Table {
		if t.IsPartition() {
			t.Privileges = oldTablesByName[t.GetName()].Privileges
		}
		return t
	})
}

// withRebuiltUntouchedExpressions returns a copy of targetSchema in which every check constraint and policy expression
// that the plan leaves untouched is as it is in rebuiltSchema, the current schema as re-created in the temporary
// database.
//
// Postgres does not always deparse a re-created expression the way it deparsed the original. An IN list on a varchar
// column, for example, deparses as an array cast to text[] the first time and as an array of casts once re-created.
// So an untouched expression in the migrated database can differ from the target schema only because validation
// re-created it.
//
// An expression is untouched if it is the same in the current and target schemas, the plan alters its check
// constraint or policy in place, and no column it references changes type or collation. The rest of the object can
// still change, e.g., by validating a check constraint or altering the roles of a policy. Whether the plan alters an
// object in place or re-creates it is decided by the same diff that generates the plan. An object the plan re-creates,
// on its own or with its table, is created from the target schema's expression, which Postgres can deparse
// differently, so it is compared as the target schema declares it: the next plan would otherwise re-create it again.
func withRebuiltUntouchedExpressions(currentSchema, rebuiltSchema, targetSchema schema.Schema) schema.Schema {
	currentTablesByName := buildSchemaObjByNameMap(currentSchema.Tables)
	rebuiltTablesByName := buildSchemaObjByNameMap(rebuiltSchema.Tables)
	return mapTables(targetSchema, func(t schema.Table) schema.Table {
		currentTable, ok := currentTablesByName[t.GetName()]
		if !ok {
			return t
		}
		rebuiltTable, ok := rebuiltTablesByName[t.GetName()]
		if !ok {
			return t
		}
		tableDiff, requiresRecreation, err := buildTableDiff(currentTable, t, 0, 0)
		if err != nil || requiresRecreation {
			return t
		}

		retypedColumns := make(map[string]bool)
		for _, colDiff := range tableDiff.columnsDiff.alters {
			if colDiff.old.Type != colDiff.new.Type || colDiff.old.Collation != colDiff.new.Collation {
				retypedColumns[colDiff.new.Name] = true
			}
		}
		referencesRetypedColumn := func(columns []string) bool {
			return slices.ContainsFunc(columns, func(c string) bool { return retypedColumns[c] })
		}

		rebuiltChecksByName := buildSchemaObjByNameMap(rebuiltTable.CheckConstraints)
		untouchedCheckExpressions := make(map[string]string)
		for _, conDiff := range tableDiff.checkConstraintDiff.alters {
			rebuiltCon, ok := rebuiltChecksByName[conDiff.new.Name]
			if ok && conDiff.old.Expression == conDiff.new.Expression && !referencesRetypedColumn(conDiff.new.KeyColumns) {
				untouchedCheckExpressions[conDiff.new.Name] = rebuiltCon.Expression
			}
		}
		checks := make([]schema.CheckConstraint, len(t.CheckConstraints))
		for i, con := range t.CheckConstraints {
			if expression, ok := untouchedCheckExpressions[con.Name]; ok {
				con.Expression = expression
			}
			checks[i] = con
		}
		t.CheckConstraints = checks

		rebuiltPoliciesByName := buildSchemaObjByNameMap(rebuiltTable.Policies)
		untouchedPolicies := make(map[string]schema.Policy)
		for _, policyDiff := range tableDiff.policiesDiff.alters {
			rebuiltPolicy, ok := rebuiltPoliciesByName[policyDiff.new.EscapedName]
			if !ok || referencesRetypedColumn(policyDiff.new.Columns) {
				continue
			}
			policy := policyDiff.new
			if policyDiff.old.UsingExpression == policy.UsingExpression {
				policy.UsingExpression = rebuiltPolicy.UsingExpression
			}
			if policyDiff.old.CheckExpression == policy.CheckExpression {
				policy.CheckExpression = rebuiltPolicy.CheckExpression
			}
			untouchedPolicies[policy.EscapedName] = policy
		}
		policies := make([]schema.Policy, len(t.Policies))
		for i, policy := range t.Policies {
			if untouchedPolicy, ok := untouchedPolicies[policy.EscapedName]; ok {
				policy = untouchedPolicy
			}
			policies[i] = policy
		}
		t.Policies = policies
		return t
	})
}

// partitionCheckConstraintAndPolicyStatements returns the statements that create the check constraints and policies
// that belong to partitions themselves.
func partitionCheckConstraintAndPolicyStatements(s schema.Schema) ([]Statement, error) {
	var statements []Statement
	for _, t := range s.Tables {
		if !t.IsPartition() {
			continue
		}
		csg := checkConstraintSQLVertexGenerator{tableName: t.SchemaQualifiedName, isNewTable: true}
		for _, c := range t.CheckConstraints {
			stmts, err := csg.Add(c)
			if err != nil {
				return nil, fmt.Errorf("check constraint %s on %s: %w", c.Name, t.GetFQEscapedName(), err)
			}
			statements = append(statements, stmts...)
		}
		psg, err := newPolicySQLVertexGenerator(nil, t)
		if err != nil {
			return nil, fmt.Errorf("creating policy sql vertex generator: %w", err)
		}
		for _, p := range t.Policies {
			partialGraph, err := psg.Add(p)
			if err != nil {
				return nil, fmt.Errorf("policy %s on %s: %w", p.EscapedName, t.GetFQEscapedName(), err)
			}
			statements = append(statements, partialGraph.statements()...)
		}
	}
	return statements, nil
}

// withoutPartitionCheckConstraintsAndPolicies returns a copy of the schema
// with every partition's check constraints and policies cleared.
func withoutPartitionCheckConstraintsAndPolicies(s schema.Schema) schema.Schema {
	return mapTables(s, func(t schema.Table) schema.Table {
		if t.IsPartition() {
			t.CheckConstraints, t.Policies = nil, nil
		}
		return t
	})
}

// clearTablePrivileges returns a copy of the schema with all table privileges cleared.
// This is used during plan validation because privilege statements are skipped (roles don't exist in temp DB).
func clearTablePrivileges(s schema.Schema) schema.Schema {
	return mapTables(s, func(t schema.Table) schema.Table {
		t.Privileges = nil
		return t
	})
}

// mapTables returns a copy of the schema with f applied to every table. The original schema is not modified.
func mapTables(s schema.Schema, f func(schema.Table) schema.Table) schema.Schema {
	tables := make([]schema.Table, len(s.Tables))
	for i, t := range s.Tables {
		tables[i] = f(t)
	}
	s.Tables = tables
	return s
}

func assertMigratedSchemaMatchesTarget(migratedSchema, targetSchema schema.Schema, planOptions *planOptions) error {
	// Clear privileges from both schemas since privilege statements are skipped during validation
	// (roles don't exist in temp DB). We make copies to avoid modifying the original schemas.
	migratedSchema = clearTablePrivileges(migratedSchema)
	targetSchema = clearTablePrivileges(targetSchema)

	toTargetSchemaStmts, err := generateMigrationStatements(migratedSchema, targetSchema, planOptions)
	if err != nil {
		return fmt.Errorf("building schema diff between migrated database and new schema: %w", err)
	}

	if len(toTargetSchemaStmts) > 0 {
		var stmtsStrs []string
		for _, stmt := range toTargetSchemaStmts {
			stmtsStrs = append(stmtsStrs, stmt.DDL)
		}
		return fmt.Errorf("validating plan failed. diff detected:\n%s", strings.Join(stmtsStrs, "\n"))
	}

	return nil
}

// executeStatementsIgnoreTimeouts executes the statements using the sql connection but ignores any provided timeouts.
// This function is currently used to validate migration plans.
func executeStatementsIgnoreTimeouts(ctx context.Context, connPool *sql.DB, statements []Statement) error {
	conn, err := connPool.Conn(ctx)
	if err != nil {
		return fmt.Errorf("getting connection from pool: %w", err)
	}
	defer conn.Close()

	// Set a session-level statement_timeout to bound the execution of the migration plan.
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("SET SESSION statement_timeout = %d", (10*time.Second).Milliseconds())); err != nil {
		return fmt.Errorf("setting statement timeout: %w", err)
	}
	// Due to the way *sql.Db works, when a statement_timeout is set for the session, it will NOT reset
	// by default when it's returned to the pool.
	//
	// We can't set the timeout at the TRANSACTION-level (for each transaction) because `ADD INDEX CONCURRENTLY`
	// must be executed within its own transaction block. Postgres will error if you try to set a TRANSACTION-level
	// timeout for it. SESSION-level statement_timeouts are respected by `ADD INDEX CONCURRENTLY`
	for _, stmt := range statements {
		if stmt.SkipValidation {
			// Skip statements that cannot be validated in temp DB (e.g., GRANT/REVOKE which reference roles
			// that don't exist in the temp DB)
			continue
		}
		if _, err := conn.ExecContext(ctx, stmt.ToSQL()); err != nil {
			return fmt.Errorf("executing migration statement: %s: %w", stmt.DDL, err)
		}
	}
	return nil
}
