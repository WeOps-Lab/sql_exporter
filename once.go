package sql_exporter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/burningalchemist/sql_exporter/config"
	"github.com/prometheus/common/model"
	"gopkg.in/yaml.v3"
)

const onceRowLimit = 100

const (
	onceErrConnect        = "connect"
	onceErrSQL            = "sql"
	onceErrTimeout        = "timeout"
	onceErrMissingColumns = "missing_columns"
	onceErrConfig         = "config"
)

type onceCollectorFile struct {
	DBType        string       `yaml:"db_type"`
	CollectorName string       `yaml:"collector_name"`
	Metrics       []onceMetric `yaml:"metrics"`
	Queries       []onceQuery  `yaml:"queries"`
}

type onceMetric struct {
	Name           string   `yaml:"metric_name"`
	KeyLabels      []string `yaml:"key_labels"`
	Values         []string `yaml:"values"`
	QueryLiteral   string   `yaml:"query"`
	QueryRef       string   `yaml:"query_ref"`
	TimestampValue string   `yaml:"timestamp_value"`
}

type onceQuery struct {
	Name  string `yaml:"query_name"`
	Query string `yaml:"query"`
}

type onceResult struct {
	DBType        string            `json:"db_type"`
	CollectorName string            `json:"collector_name"`
	Success       bool              `json:"success"`
	Error         string            `json:"error"`
	ErrorType     string            `json:"error_type"`
	RowLimit      int               `json:"row_limit"`
	Queries       []onceQueryResult `json:"queries"`
}

type onceQueryResult struct {
	QueryName  string   `json:"query_name"`
	Success    bool     `json:"success"`
	Error      string   `json:"error"`
	ErrorType  string   `json:"error_type"`
	DurationMs float64  `json:"duration_ms"`
	Columns    []string `json:"columns"`
	Rows       [][]any  `json:"rows"`
	RowCount   int      `json:"row_count"`
	Truncated  bool     `json:"truncated"`
}

type onceExecQuery struct {
	Name            string
	SQL             string
	RequiredColumns []string
}

// RunOnce loads the WeOps collector file, connects with existing env vars, executes
// each query once, writes JSON to w, and returns. It does not start an HTTP server.
func RunOnce(collectorFile string, w io.Writer) error {
	result := onceResult{
		RowLimit: onceRowLimit,
		Queries:  []onceQueryResult{},
	}

	if strings.TrimSpace(collectorFile) == "" {
		return writeOnceResult(w, failOnce(result, onceErrConfig, "missing --collector.file"))
	}

	parsed, err := loadOnceCollector(collectorFile)
	if err != nil {
		return writeOnceResult(w, failOnce(result, onceErrConfig, err.Error()))
	}
	result.CollectorName = parsed.CollectorName

	resolvedType := strings.ToLower(strings.TrimSpace(parsed.DBType))
	if resolvedType == "" {
		resolvedType = strings.ToLower(strings.TrimSpace(os.Getenv("SQL_EXPORTER_DB_TYPE")))
	}
	driverType, dsn, err := buildDSN(resolvedType)
	if err != nil {
		result.DBType = resolvedType
		return writeOnceResult(w, failOnce(result, onceErrConfig, err.Error()))
	}
	result.DBType = driverType
	dbType = driverType

	queries := collectOnceQueries(parsed)
	if len(queries) == 0 {
		return writeOnceResult(w, failOnce(result, onceErrConfig, "no queries found in collector file"))
	}

	ctx, cancel := onceTimeoutContext()
	defer cancel()

	globals := onceGlobalConfig()
	conn, err := OpenConnection(ctx, "once", dsn, globals.MaxConns, globals.MaxIdleConns, globals.MaxConnLifetime)
	if err != nil {
		return writeOnceResult(w, failOnce(result, classifyOnceError(ctx, err, onceErrConnect), err.Error()))
	}
	defer conn.Close()

	if err := PingDB(ctx, conn); err != nil {
		return writeOnceResult(w, failOnce(result, classifyOnceError(ctx, err, onceErrConnect), err.Error()))
	}

	result.Success = true
	for _, q := range queries {
		qr := executeOnceQuery(ctx, conn, q)
		if !qr.Success {
			result.Success = false
		}
		result.Queries = append(result.Queries, qr)
	}
	return writeOnceResult(w, result)
}

func loadOnceCollector(path string) (*onceCollectorFile, error) {
	buf, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	parsed := &onceCollectorFile{}
	if err := yaml.Unmarshal(buf, parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

func collectOnceQueries(parsed *onceCollectorFile) []onceExecQuery {
	named := make(map[string]string, len(parsed.Queries))
	order := make([]string, 0, len(parsed.Queries)+len(parsed.Metrics))
	required := make(map[string][]string)

	addRequired := func(name string, cols []string) {
		if name == "" {
			return
		}
		seen := make(map[string]bool, len(required[name]))
		for _, c := range required[name] {
			seen[c] = true
		}
		for _, c := range cols {
			c = strings.TrimSpace(c)
			if c == "" || seen[c] {
				continue
			}
			required[name] = append(required[name], c)
			seen[c] = true
		}
	}

	for _, q := range parsed.Queries {
		name := strings.TrimSpace(q.Name)
		if name == "" || strings.TrimSpace(q.Query) == "" {
			continue
		}
		if _, exists := named[name]; !exists {
			order = append(order, name)
		}
		named[name] = q.Query
	}

	for _, m := range parsed.Metrics {
		cols := append([]string{}, m.KeyLabels...)
		cols = append(cols, m.Values...)
		if m.TimestampValue != "" {
			cols = append(cols, m.TimestampValue)
		}
		if ref := strings.TrimSpace(m.QueryRef); ref != "" {
			addRequired(ref, cols)
			continue
		}
		name := strings.TrimSpace(m.Name)
		sqlText := strings.TrimSpace(m.QueryLiteral)
		if name == "" || sqlText == "" {
			continue
		}
		if _, exists := named[name]; !exists {
			order = append(order, name)
		}
		named[name] = m.QueryLiteral
		addRequired(name, cols)
	}

	out := make([]onceExecQuery, 0, len(order))
	for _, name := range order {
		out = append(out, onceExecQuery{
			Name:            name,
			SQL:             named[name],
			RequiredColumns: required[name],
		})
	}
	return out
}

func executeOnceQuery(ctx context.Context, conn *sql.DB, q onceExecQuery) onceQueryResult {
	res := onceQueryResult{
		QueryName: q.Name,
		Columns:   []string{},
		Rows:      [][]any{},
	}
	start := time.Now()
	rows, err := conn.QueryContext(ctx, q.SQL)
	if err != nil {
		res.DurationMs = durationMs(start)
		res.ErrorType = classifyOnceError(ctx, err, onceErrSQL)
		res.Error = redactSecrets(err.Error())
		return res
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		res.DurationMs = durationMs(start)
		res.ErrorType = classifyOnceError(ctx, err, onceErrSQL)
		res.Error = redactSecrets(err.Error())
		return res
	}
	res.Columns = columns

	if missing := missingOnceColumns(q.RequiredColumns, columns); len(missing) > 0 {
		res.DurationMs = durationMs(start)
		res.ErrorType = onceErrMissingColumns
		res.Error = fmt.Sprintf("missing configured columns: %s", strings.Join(missing, ", "))
		// Still collect preview rows so the debug UI can show what the query returned.
	}

	for rows.Next() {
		if len(res.Rows) >= onceRowLimit {
			res.Truncated = true
			res.RowCount++
			continue
		}
		raw := make([]any, len(columns))
		dest := make([]any, len(columns))
		for i := range raw {
			dest[i] = &raw[i]
		}
		if err := rows.Scan(dest...); err != nil {
			res.DurationMs = durationMs(start)
			res.ErrorType = classifyOnceError(ctx, err, onceErrSQL)
			res.Error = redactSecrets(err.Error())
			return res
		}
		row := make([]any, len(columns))
		for i, v := range raw {
			row[i] = redactOnceValue(normalizeOnceValue(v))
		}
		res.Rows = append(res.Rows, row)
		res.RowCount++
	}
	if err := rows.Err(); err != nil {
		res.DurationMs = durationMs(start)
		res.ErrorType = classifyOnceError(ctx, err, onceErrSQL)
		res.Error = redactSecrets(err.Error())
		return res
	}

	res.DurationMs = durationMs(start)
	if res.ErrorType == onceErrMissingColumns {
		return res
	}
	res.Success = true
	return res
}

func missingOnceColumns(required, actual []string) []string {
	if len(required) == 0 {
		return nil
	}
	have := make(map[string]bool, len(actual))
	for _, c := range actual {
		have[c] = true
	}
	missing := make([]string, 0)
	for _, c := range required {
		if !have[c] {
			missing = append(missing, c)
		}
	}
	return missing
}

func normalizeOnceValue(v any) any {
	switch val := v.(type) {
	case nil:
		return nil
	case []byte:
		return string(val)
	case time.Time:
		return val.Format(time.RFC3339Nano)
	default:
		return val
	}
}

func onceTimeoutContext() (context.Context, context.CancelFunc) {
	timeout := onceScrapeTimeout()
	if timeout <= 0 {
		return context.WithCancel(context.Background())
	}
	return context.WithTimeout(context.Background(), timeout)
}

func onceScrapeTimeout() time.Duration {
	// Same defaults and env names as config.Load / NewExporter.
	timeout := 10 * time.Second
	if parsed, err := model.ParseDuration(config.GetEnvWithDefault("SCRAPE_TIMEOUT", "10s")); err == nil {
		timeout = time.Duration(parsed)
	}
	if scrapeTimeoutOffset != "" {
		if parsed, err := model.ParseDuration(scrapeTimeoutOffset); err == nil {
			timeout = time.Duration(parsed)
		}
	}
	return timeout
}

func onceGlobalConfig() *config.GlobalConfig {
	gc := &config.GlobalConfig{}
	_ = gc.UnmarshalYAML(func(any) error { return nil })
	config.SetIntFromEnv("MAX_CONNECTIONS", "3", func(i int) { gc.MaxConns = i })
	config.SetIntFromEnv("MAX_IDLE_CONNECTIONS", "3", func(i int) { gc.MaxIdleConns = i })
	config.SetTimeDurationFromEnv("MAX_CONNECTION_LIFETIME", "5m", func(d time.Duration) { gc.MaxConnLifetime = d })
	return gc
}

func classifyOnceError(ctx context.Context, err error, fallback string) string {
	if err == nil {
		return ""
	}
	if ctx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded) {
		return onceErrTimeout
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded") || strings.Contains(msg, "i/o timeout") {
		return onceErrTimeout
	}
	return fallback
}

func failOnce(result onceResult, errType, errMsg string) onceResult {
	result.Success = false
	result.ErrorType = errType
	result.Error = redactSecrets(errMsg)
	return result
}

func writeOnceResult(w io.Writer, result onceResult) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(result); err != nil {
		return err
	}
	if !result.Success {
		return errors.New(result.Error)
	}
	return nil
}

func durationMs(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000.0
}

func redactSecrets(msg string) string {
	if msg == "" {
		return msg
	}
	secrets := []string{
		os.Getenv("SQL_EXPORTER_PASS"),
		rawPassword,
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, secret, "***")
	}
	return msg
}

func redactOnceValue(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	return redactSecrets(s)
}
