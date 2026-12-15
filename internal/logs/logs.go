// Package logs is services/log_service.py: call and account logs, plus the daily counts of images
// returned, which the overview reads. Listing and the count windows are added with step 6.
package logs

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"github.com/basketikun/chatgpt2api/internal/pyval"
	"gorm.io/gorm/clause"
)

const (
	TypeCall    = "call"
	TypeAccount = "account"
)

// Entry is one line of logs.jsonl.
type Entry struct {
	ID string `gorm:"type:varchar(32);primaryKey"`
	// Seq keeps the append order of logs.jsonl (newest = highest), including lines in the same second.
	Seq     int64  `gorm:"not null;default:0;index"`
	Time    string `gorm:"type:varchar(19);not null;index"` // server local time, "2006-01-02 15:04:05"
	Type    string `gorm:"type:varchar(16);not null;index"`
	Summary string `gorm:"type:text;not null"`
	Detail  string `gorm:"type:text;not null"` // JSON object
}

func (Entry) TableName() string { return "compat_logs" }

// DailyCount is one day of image_output_counts.json (days are UTC+8, as in Python).
type DailyCount struct {
	Day         string `gorm:"type:varchar(10);primaryKey"`
	Edits       int64  `gorm:"not null;default:0"`
	Generations int64  `gorm:"not null;default:0"`
}

func (DailyCount) TableName() string { return "compat_image_output_counts" }

// Service writes and reads logs.
type Service struct {
	db      *gorm.DB
	now     func() time.Time
	loc     *time.Location // server-local zone of the time column; nil = time.Local
	lastSeq atomic.Int64

	// Daily image counts are added up in memory and written by one goroutine: every successful
	// image call bumps the same row, and doing that inside each call's transaction made concurrent
	// calls wait for each other's commit. Reads add what is not written yet, so counts stay exact.
	commitMu  sync.RWMutex // a count write commits under it; reads of the counts share it
	countMu   sync.Mutex
	countCond *sync.Cond
	pending   map[countKey]int64 // not written yet
	inWrite   map[countKey]int64 // being written
	countBusy bool
}

type countKey struct{ day, column string }

// nextSeq is strictly increasing: nanoseconds, bumped past the previous value when the clock repeats.
func (s *Service) nextSeq() int64 {
	for {
		last := s.lastSeq.Load()
		next := max(time.Now().UnixNano(), last+1)
		if s.lastSeq.CompareAndSwap(last, next) {
			return next
		}
	}
}

func New(db *gorm.DB) *Service {
	s := &Service{db: db, now: time.Now, pending: map[countKey]int64{}}
	s.countCond = sync.NewCond(&s.countMu)
	return s
}

// Migrate creates the log tables.
func Migrate(db *gorm.DB) error { return db.AutoMigrate(&Entry{}, &DailyCount{}) }

func newID() string {
	buf := make([]byte, 16)
	rand.Read(buf)
	return hex.EncodeToString(buf)
}

var beijing = time.FixedZone("UTC+8", 8*3600)

// Add appends one log entry and, for a successful image call, adds its images to the daily count.
func (s *Service) Add(kind, summary string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	now := s.now()
	entry := Entry{ID: newID(), Seq: s.nextSeq(), Time: now.Format("2006-01-02 15:04:05"), Type: kind, Summary: summary, Detail: string(raw)}
	if err := s.db.Create(&entry).Error; err != nil {
		return err
	}
	if day, column, count, ok := successImages(kind, detail, now); ok {
		s.addCount(countKey{day, column}, int64(count))
	}
	return nil
}

func (s *Service) addCount(key countKey, n int64) {
	s.countMu.Lock()
	defer s.countMu.Unlock()
	s.pending[key] += n
	if !s.countBusy {
		s.countBusy = true
		go s.writeCounts()
	}
}

// writeCounts writes the pending counts, merged, until there are none. After a failed write the
// counts stay pending (still included in reads) and the next count or Flush tries again.
func (s *Service) writeCounts() {
	for {
		s.countMu.Lock()
		if len(s.pending) == 0 {
			s.countBusy = false
			s.countCond.Broadcast()
			s.countMu.Unlock()
			return
		}
		s.inWrite, s.pending = s.pending, map[countKey]int64{}
		batch := s.inWrite
		s.countMu.Unlock()

		// a reader sees the batch either in the table or in inWrite, never in neither
		s.commitMu.Lock()
		err := s.db.Transaction(func(tx *gorm.DB) error {
			for key, n := range batch {
				row := DailyCount{Day: key.day}
				if key.column == "edits" {
					row.Edits = n
				} else {
					row.Generations = n
				}
				if err := tx.Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "day"}},
					DoUpdates: clause.Assignments(map[string]any{key.column: gorm.Expr("compat_image_output_counts."+key.column+" + ?", n)}),
				}).Create(&row).Error; err != nil {
					return err
				}
			}
			return nil
		})
		s.countMu.Lock()
		s.inWrite = nil
		s.commitMu.Unlock()
		if err != nil {
			log.Printf("image count write failed (kept, retried with the next count): %v", err)
			for key, n := range batch {
				s.pending[key] += n
			}
			s.countBusy = false
			s.countCond.Broadcast()
			s.countMu.Unlock()
			return
		}
		s.countMu.Unlock()
	}
}

// unwritten is what the database does not have yet.
func (s *Service) unwritten() map[countKey]int64 {
	s.countMu.Lock()
	defer s.countMu.Unlock()
	out := map[countKey]int64{}
	for _, m := range []map[countKey]int64{s.pending, s.inWrite} {
		for key, n := range m {
			out[key] += n
		}
	}
	return out
}

// Flush waits until every count added so far is written (shutdown, backups, tests).
func (s *Service) Flush() {
	s.countMu.Lock()
	defer s.countMu.Unlock()
	if !s.countBusy && len(s.pending) > 0 { // left over from a failed write: one more try
		s.countBusy = true
		go s.writeCounts()
	}
	for s.countBusy {
		s.countCond.Wait()
	}
}

// successImages is log_service._success_images: a successful /v1/images/* call counts its urls,
// on the UTC+8 day of the log time.
func successImages(kind string, detail map[string]any, at time.Time) (string, string, int, bool) {
	if kind != TypeCall || detail["status"] != "success" {
		return "", "", 0, false
	}
	column := map[string]string{"/v1/images/edits": "edits", "/v1/images/generations": "generations"}[stringOf(detail["endpoint"])]
	urls, _ := detail["urls"].([]any)
	if strs, ok := detail["urls"].([]string); ok {
		urls = make([]any, len(strs))
	}
	if column == "" || len(urls) == 0 {
		return "", "", 0, false
	}
	return at.In(beijing).Format("2006-01-02"), column, len(urls), true
}

func stringOf(value any) string {
	text, _ := value.(string)
	return text
}

// Item is one log as the API returns it.
func (e Entry) Item() map[string]any {
	decoder := json.NewDecoder(bytes.NewReader([]byte(e.Detail)))
	decoder.UseNumber()
	var detail any
	if decoder.Decode(&detail) != nil {
		detail = map[string]any{}
	}
	return map[string]any{"id": e.ID, "time": e.Time, "type": e.Type, "summary": e.Summary, "detail": detail}
}

// ListLimit is LOG_LIST_LIMIT: the logs page gets at most this many, newest first.
const ListLimit = 200

// errorStatuses are ERROR_STATUSES: failed calls, accounts marked 异常, failed operations; a detail
// with an error counts too.
var errorStatuses = map[string]bool{"failed": true, "异常": true, "失败": true}

// IsErrorLog is is_error_log.
func IsErrorLog(item map[string]any) bool {
	detail, ok := item["detail"].(map[string]any)
	if !ok {
		return false
	}
	status, _ := detail["status"].(string)
	return pyval.Truthy(detail["error"]) || errorStatuses[status]
}

// SearchText is log_search_text: the summary and every value in the detail (not field names), lower case.
func SearchText(item map[string]any) string {
	summary, _ := item["summary"].(string)
	parts := []string{summary}
	var walk func(value any)
	walk = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			for _, child := range v {
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		case nil:
		case string:
			parts = append(parts, v)
		case bool:
			parts = append(parts, map[bool]string{true: "True", false: "False"}[v])
		case json.Number:
			parts = append(parts, v.String())
		default:
			parts = append(parts, fmt.Sprint(v))
		}
	}
	walk(item["detail"])
	return strings.ToLower(strings.Join(parts, "\n"))
}

// Filter is what /api/logs asks for.
type Filter struct {
	Type      string
	StartDate string // UTC+8 days, as the page shows them
	EndDate   string
	ErrorOnly bool
	Keyword   string
	Limit     int
}

// utc8DayStartLocal is _utc8_day_start_as_server_local: 00:00 of a UTC+8 day as the server-local
// "YYYY-MM-DD HH:MM:SS" the time column holds; "" when the date is not one.
func (s *Service) utc8DayStartLocal(day string, offsetDays int) string {
	at, err := time.ParseInLocation("2006-01-02", day, beijing)
	if err != nil {
		return ""
	}
	return at.AddDate(0, 0, offsetDays).In(s.location()).Format("2006-01-02 15:04:05")
}

func (s *Service) location() *time.Location {
	if s.loc != nil {
		return s.loc
	}
	return time.Local
}

// escapeLike escapes LIKE wildcards with "!".
func escapeLike(text string) string {
	return strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(text)
}

// List is log_service.list for the logs page (main 3f872bd, dcc76ae): the newest matching entries.
// Days are UTC+8 days (times are stored in server-local time). ErrorOnly keeps errors (IsErrorLog);
// Keyword is case-insensitive over the summary and the detail's values. The SQL narrows the rows
// first (a substring that every match must contain); the exact rules run on what comes back, in
// batches, until Limit matches.
func (s *Service) ListFiltered(f Filter) ([]map[string]any, error) {
	if f.Limit <= 0 {
		return []map[string]any{}, nil
	}
	query := s.db.Model(&Entry{})
	if f.Type != "" {
		query = query.Where("type = ?", f.Type)
	}
	if f.StartDate != "" {
		if local := s.utc8DayStartLocal(f.StartDate, 0); local != "" {
			query = query.Where("time >= ?", local)
		} else {
			query = query.Where("time >= ?", f.StartDate)
		}
	}
	if f.EndDate != "" {
		if local := s.utc8DayStartLocal(f.EndDate, 1); local != "" {
			query = query.Where("time < ?", local)
		} else {
			query = query.Where("time < ?", f.EndDate+"~") // the whole end day: "~" sorts after any time text
		}
	}
	needle := strings.ToLower(strings.TrimSpace(f.Keyword))
	if needle != "" {
		// the detail column is JSON: quotes, backslashes and <>& are escaped there, so look for the
		// escaped spelling in it and the plain one in the summary
		raw, _ := json.Marshal(needle)
		escaped := string(raw[1 : len(raw)-1])
		query = query.Where("(LOWER(summary) LIKE ? ESCAPE '!' OR LOWER(detail) LIKE ? ESCAPE '!')",
			"%"+escapeLike(needle)+"%", "%"+escapeLike(escaped)+"%")
	}
	if f.ErrorOnly {
		markers := []string{`"error"`, `"failed"`, `"异常"`, `"失败"`}
		conditions := make([]string, len(markers))
		args := make([]any, len(markers))
		for i, marker := range markers {
			conditions[i] = "detail LIKE ?"
			args[i] = "%" + marker + "%"
		}
		query = query.Where("("+strings.Join(conditions, " OR ")+")", args...)
	}
	items := []map[string]any{}
	const batch = 500
	var before int64
	for first := true; ; first = false {
		page := query.Session(&gorm.Session{})
		if !first {
			page = page.Where("seq < ?", before)
		}
		var rows []Entry
		if err := page.Order("seq DESC").Limit(batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			item := row.Item()
			if f.ErrorOnly && !IsErrorLog(item) {
				continue
			}
			if needle != "" && !strings.Contains(SearchText(item), needle) {
				continue
			}
			items = append(items, item)
			if len(items) >= f.Limit {
				return items, nil
			}
		}
		if len(rows) < batch {
			return items, nil
		}
		before = rows[len(rows)-1].Seq
	}
}

// List keeps the old call: type and day range only.
func (s *Service) List(kind, startDate, endDate string, limit int) ([]map[string]any, error) {
	return s.ListFiltered(Filter{Type: kind, StartDate: startDate, EndDate: endDate, Limit: limit})
}

// Delete removes entries by id and reports how many existed.
func (s *Service) Delete(ids []string) (int64, error) {
	wanted := []string{}
	for _, id := range ids {
		if id != "" {
			wanted = append(wanted, id)
		}
	}
	if len(wanted) == 0 {
		return 0, nil
	}
	result := s.db.Where("id IN ?", wanted).Delete(&Entry{})
	return result.RowsAffected, result.Error
}

// ImageOutputCounts is image_output_counts: successful images per kind in UTC+8 windows.
func (s *Service) ImageOutputCounts(now time.Time) (map[string]map[string]int64, error) {
	var rows []DailyCount
	s.commitMu.RLock()
	err := s.db.Find(&rows).Error
	unwritten := s.unwritten()
	s.commitMu.RUnlock()
	if err != nil {
		return nil, err
	}
	for key, n := range unwritten {
		row := DailyCount{Day: key.day}
		if key.column == "edits" {
			row.Edits = n
		} else {
			row.Generations = n
		}
		rows = append(rows, row)
	}
	today := now.In(beijing)
	day := func(offset int) string { return today.AddDate(0, 0, -offset).Format("2006-01-02") }
	windows := map[string][2]string{
		"today": {day(0), day(0)}, "yesterday": {day(1), day(1)}, "d7": {day(6), day(0)}, "d14": {day(13), day(0)},
		"d15": {day(14), day(0)}, "d30": {day(29), day(0)}, "all": {"0000-00-00", day(0)},
	}
	counts := map[string]map[string]int64{"edits": {}, "generations": {}}
	for key := range windows {
		counts["edits"][key], counts["generations"][key] = 0, 0
	}
	for _, row := range rows {
		if _, err := time.Parse("2006-01-02", row.Day); err != nil {
			continue
		}
		for key, window := range windows {
			if window[0] <= row.Day && row.Day <= window[1] {
				counts["edits"][key] += row.Edits
				counts["generations"][key] += row.Generations
			}
		}
	}
	return counts, nil
}

// ExportJSONL writes every entry as logs.jsonl lines, oldest first (backups).
func (s *Service) ExportJSONL() ([]byte, error) {
	var rows []Entry
	if err := s.db.Order("seq ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	for _, row := range rows {
		item := row.Item()
		line, err := json.Marshal(map[string]any{"id": item["id"], "time": item["time"], "type": item["type"], "summary": item["summary"], "detail": item["detail"]})
		if err != nil {
			continue
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}
