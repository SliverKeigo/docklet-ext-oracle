// The process protocol of docklet-driver-api (`protocol.rs`), which Docklet
// speaks to every driver: one JSON request per line on stdin, one JSON
// response per line on stdout, each request answered on a goroutine of its
// own so a cancel reaches a running query. The JSON shapes are the ones
// `docklet-driver-api` serializes; field names are camelCase.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

// APIVersion is the docklet-driver-api version these shapes follow.
const APIVersion = "0.1.2"

// ConnectionConfig is the Oracle variant of the API's ConnectionConfig
// (`{"kind":"oracle", ...}`).
type ConnectionConfig struct {
	Kind        string `json:"kind"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	ServiceName string `json:"serviceName"`
	// "serviceName" (the default) or "sid".
	ConnectBy string `json:"connectBy"`
	User      string `json:"user"`
	// "disable" (default), "prefer", or "require".
	SSLMode string `json:"sslMode,omitempty"`
}

type QueryRequest struct {
	QueryID       string `json:"queryId"`
	SQL           string `json:"sql"`
	MaxRows       uint32 `json:"maxRows"`
	AllowMutation bool   `json:"allowMutation"`
}

// Request is any call: `op` says which, and the fields it needs are set.
type Request struct {
	ID         uint64            `json:"id"`
	Op         string            `json:"op"`
	Config     *ConnectionConfig `json:"config"`
	Password   *string           `json:"password"`
	Connection string            `json:"connection"`
	Schema     string            `json:"schema"`
	Table      string            `json:"table"`
	Name       string            `json:"name"`
	Query      string            `json:"query"`
	Request    *QueryRequest     `json:"request"`
	On         bool              `json:"on"`
	Kind       string            `json:"kind"`
}

// SchemaObject: an object an export can write.
type SchemaObject struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Tables: the tables of the same schema its foreign keys point to.
	References []string `json:"references"`
}

// ExportedDdl: an object's DDL for an export script, a table's foreign keys apart.
type ExportedDdl struct {
	DDL         string `json:"ddl"`
	ForeignKeys string `json:"foreignKeys"`
}

type Response struct {
	ID    uint64         `json:"id"`
	OK    any            `json:"ok,omitempty"`
	Error *DatabaseError `json:"error,omitempty"`
}

// DatabaseError is the API's error enum, tagged by `code`.
type DatabaseError struct {
	Code       string  `json:"code"`
	Message    string  `json:"message,omitempty"`
	Kind       string  `json:"kind,omitempty"`
	Operation  string  `json:"operation,omitempty"`
	Connection string  `json:"connection,omitempty"`
	Query      string  `json:"query,omitempty"`
	SQLState   *string `json:"sqlState,omitempty"`
}

func (e *DatabaseError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

func internalError(format string, args ...any) *DatabaseError {
	return &DatabaseError{Code: "internal", Message: fmt.Sprintf(format, args...)}
}

func invalidConfig(message string) *DatabaseError {
	return &DatabaseError{Code: "invalidConfig", Message: message}
}

type Hello struct {
	Kind          string `json:"kind"`
	APIVersion    string `json:"apiVersion"`
	DriverVersion string `json:"driverVersion"`
}

type ConnectionSummary struct {
	ID            string  `json:"id"`
	Kind          string  `json:"kind"`
	ServerVersion *string `json:"serverVersion"`
}

type SchemaInfo struct {
	Name string `json:"name"`
}

type TableInfo struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
	// "table" or "view".
	Kind string `json:"kind"`
}

type ColumnInfo struct {
	Name         string  `json:"name"`
	DataType     string  `json:"dataType"`
	Nullable     bool    `json:"nullable"`
	PrimaryKey   bool    `json:"primaryKey"`
	DefaultValue *string `json:"defaultValue"`
	Comment      *string `json:"comment,omitempty"`
}

type TableDescription struct {
	Table   TableInfo    `json:"table"`
	Columns []ColumnInfo `json:"columns"`
}

type QueryColumn struct {
	Name     string `json:"name"`
	DataType string `json:"dataType"`
}

// Value is a cell: `{"type":"null"}`, `{"type":"int","value":1}`, ...
type Value struct {
	Type  string `json:"type"`
	Value any    `json:"value,omitempty"`
}

type QueryResult struct {
	QueryID      string        `json:"queryId"`
	Columns      []QueryColumn `json:"columns"`
	Rows         [][]Value     `json:"rows"`
	RowsAffected *int64        `json:"rowsAffected"`
	Truncated    bool          `json:"truncated"`
	ElapsedMs    int64         `json:"elapsedMs"`
	// A transaction is open on the session: changes wait for commit or rollback.
	InTransaction bool `json:"inTransaction"`
}

type IndexColumn struct {
	Name       string `json:"name"`
	Descending bool   `json:"descending"`
	Expression bool   `json:"expression"`
}

type IndexInfo struct {
	Name       string        `json:"name"`
	Columns    []IndexColumn `json:"columns"`
	Unique     bool          `json:"unique"`
	IndexType  string        `json:"indexType"`
	Status     string        `json:"status"`
	Constraint *string       `json:"constraint"`
}

type ForeignKeyTarget struct {
	Schema   string   `json:"schema"`
	Table    string   `json:"table"`
	Columns  []string `json:"columns"`
	OnDelete string   `json:"onDelete"`
}

type ConstraintInfo struct {
	Name string `json:"name"`
	// "primaryKey", "unique", "check" or "foreignKey".
	Kind          string            `json:"kind"`
	Columns       []string          `json:"columns"`
	Enabled       bool              `json:"enabled"`
	Validated     bool              `json:"validated"`
	GeneratedName bool              `json:"generatedName"`
	Condition     *string           `json:"condition"`
	References    *ForeignKeyTarget `json:"references"`
}

type ReferencingKey struct {
	Name              string   `json:"name"`
	Schema            string   `json:"schema"`
	Table             string   `json:"table"`
	Columns           []string `json:"columns"`
	ReferencedColumns []string `json:"referencedColumns"`
	OnDelete          string   `json:"onDelete"`
	Enabled           bool     `json:"enabled"`
}

type TriggerInfo struct {
	Name    string `json:"name"`
	Timing  string `json:"timing"`
	Event   string `json:"event"`
	Enabled bool   `json:"enabled"`
	Source  string `json:"source"`
}

type TableStats struct {
	NumRows      *int64  `json:"numRows"`
	SizeBytes    *int64  `json:"sizeBytes"`
	Tablespace   *string `json:"tablespace"`
	Partitioned  bool    `json:"partitioned"`
	Temporary    bool    `json:"temporary"`
	Created      *string `json:"created"`
	LastDDL      *string `json:"lastDdl"`
	LastAnalyzed *string `json:"lastAnalyzed"`
}

type TableDetails struct {
	Comment      *string          `json:"comment"`
	Indexes      []IndexInfo      `json:"indexes"`
	Constraints  []ConstraintInfo `json:"constraints"`
	ReferencedBy []ReferencingKey `json:"referencedBy"`
	Triggers     []TriggerInfo    `json:"triggers"`
	Stats        TableStats       `json:"stats"`
	ViewQuery    *string          `json:"viewQuery"`
}

// Driver is what the protocol serves: the API's DatabaseDriver.
type Driver interface {
	Check() (string, error)
	Connect(config ConnectionConfig, password *string) (ConnectionSummary, error)
	TestConnection(config ConnectionConfig, password *string) (ConnectionSummary, error)
	Disconnect(connection string) error
	ListSchemas(connection string) ([]SchemaInfo, error)
	ListTables(connection, schema string) ([]TableInfo, error)
	ListViews(connection, schema string) ([]TableInfo, error)
	DescribeTable(connection, schema, table string) (TableDescription, error)
	ExecuteQuery(connection string, request QueryRequest) (QueryResult, error)
	CancelQuery(connection, query string) error
	DescribeDetails(connection, schema, table string) (TableDetails, error)
	ObjectDDL(connection, schema, name string) (string, error)
	ListObjects(connection, schema string) ([]SchemaObject, error)
	ExportDDL(connection, schema, kind, name string) (ExportedDdl, error)
	SetAutoCommit(connection string, on bool) error
	Commit(connection string) error
	Rollback(connection string) error
}

func handle(driver Driver, version string, r Request) (any, error) {
	needConfig := func() (ConnectionConfig, error) {
		if r.Config == nil {
			return ConnectionConfig{}, invalidConfig("config is required")
		}
		return *r.Config, nil
	}
	switch r.Op {
	case "hello":
		return Hello{Kind: "oracle", APIVersion: APIVersion, DriverVersion: version}, nil
	case "check":
		return driver.Check()
	case "connect":
		config, err := needConfig()
		if err != nil {
			return nil, err
		}
		return driver.Connect(config, r.Password)
	case "testConnection":
		config, err := needConfig()
		if err != nil {
			return nil, err
		}
		return driver.TestConnection(config, r.Password)
	case "disconnect":
		return nil, driver.Disconnect(r.Connection)
	case "listSchemas":
		return driver.ListSchemas(r.Connection)
	case "listTables":
		return driver.ListTables(r.Connection, r.Schema)
	case "listViews":
		return driver.ListViews(r.Connection, r.Schema)
	case "describeTable":
		return driver.DescribeTable(r.Connection, r.Schema, r.Table)
	case "executeQuery":
		if r.Request == nil {
			return nil, internalError("bad request: request is required")
		}
		return driver.ExecuteQuery(r.Connection, *r.Request)
	case "cancelQuery":
		return nil, driver.CancelQuery(r.Connection, r.Query)
	case "describeDetails":
		return driver.DescribeDetails(r.Connection, r.Schema, r.Table)
	case "objectDdl":
		return driver.ObjectDDL(r.Connection, r.Schema, r.Name)
	case "listObjects":
		return driver.ListObjects(r.Connection, r.Schema)
	case "exportDdl":
		return driver.ExportDDL(r.Connection, r.Schema, r.Kind, r.Name)
	case "setAutoCommit":
		return nil, driver.SetAutoCommit(r.Connection, r.On)
	case "commit":
		return nil, driver.Commit(r.Connection)
	case "rollback":
		return nil, driver.Rollback(r.Connection)
	}
	return nil, &DatabaseError{Code: "unsupported", Kind: "oracle", Operation: r.Op}
}

func asDatabaseError(err error) *DatabaseError {
	if e, ok := err.(*DatabaseError); ok {
		return e
	}
	return internalError("%v", err)
}

// Serve answers requests from input on output until input ends.
func Serve(driver Driver, version string, input io.Reader, output io.Writer) error {
	var lock sync.Mutex
	writer := bufio.NewWriterSize(output, 256*1024)
	enc := json.NewEncoder(writer)
	enc.SetEscapeHTML(false)
	write := func(response Response) {
		lock.Lock()
		defer lock.Unlock()
		if err := enc.Encode(response); err != nil {
			_ = enc.Encode(Response{ID: response.ID, Error: internalError("driver reply: %v", err)})
		}
		_ = writer.Flush()
	}
	reader := bufio.NewReaderSize(input, 64*1024)
	var running sync.WaitGroup
	defer running.Wait()
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var request Request
			if jsonErr := json.Unmarshal(line, &request); jsonErr != nil {
				write(Response{ID: request.ID, Error: internalError("bad request: %v", jsonErr)})
			} else {
				running.Add(1)
				go func() {
					defer running.Done()
					ok, err := handle(driver, version, request)
					if err != nil {
						write(Response{ID: request.ID, Error: asDatabaseError(err)})
					} else {
						write(Response{ID: request.ID, OK: nullable(ok)})
					}
				}()
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// nullable makes a nil answer `"ok":null` rather than no `ok` at all.
func nullable(v any) any {
	if v == nil {
		return json.RawMessage("null")
	}
	return v
}
