// Copyright Contributors to the Open Cluster Management project

// Package postgres provides shared PostgreSQL initialization SQL.
package postgres

import _ "embed"

// SchemaSQL creates the search schema, tables and indexes.
//
//go:embed schema.sql
var SchemaSQL string

// FunctionsAndTriggersSQL must be executed after SchemaSQL.
//
//go:embed functions_and_triggers.sql
var FunctionsAndTriggersSQL string
