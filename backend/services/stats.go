package services

import (
	"context"
	"fmt"
	"strings"
	"time"

	"oneimg/backend/models"

	"gorm.io/gorm"
)

type StatsService struct {
	db  *gorm.DB
	now func() time.Time
}

type TrendPoint struct {
	Date       string
	Count      int64
	ImageCount int64
	VideoCount int64
}

type FormatStat struct {
	Format string
	Count  int64
	Size   int64
}

type SizeStat struct {
	Range string
	Count int64
}

type DashboardStats struct {
	TotalImages       int64
	TotalVideos       int64
	ImageSize         int64
	VideoSize         int64
	TodayImageUploads int64
	TodayVideoUploads int64
	MonthImageUploads int64
	MonthVideoUploads int64
	TotalSize         int64
	TodayUploads      int64
	MonthUploads      int64
	RecentImages      []ImageRecord
	UploadTrend       []TrendPoint
	FormatStats       []FormatStat
	SizeDistribution  []SizeStat
}

type dashboardAggregate struct {
	TotalImages       int64 `gorm:"column:total_images"`
	TotalVideos       int64 `gorm:"column:total_videos"`
	TotalSize         int64 `gorm:"column:total_size"`
	VideoSize         int64 `gorm:"column:video_size"`
	TodayUploads      int64 `gorm:"column:today_uploads"`
	TodayVideoUploads int64 `gorm:"column:today_video_uploads"`
	MonthUploads      int64 `gorm:"column:month_uploads"`
	MonthVideoUploads int64 `gorm:"column:month_video_uploads"`
	Size0             int64 `gorm:"column:size_0"`
	Size1             int64 `gorm:"column:size_1"`
	Size2             int64 `gorm:"column:size_2"`
	Size3             int64 `gorm:"column:size_3"`
	Size4             int64 `gorm:"column:size_4"`
	Size5             int64 `gorm:"column:size_5"`
}

type trendBucket struct {
	start time.Time
	end   time.Time
	label string
}

type trendRow struct {
	BucketIdx int   `gorm:"column:bucket_idx"`
	Total     int64 `gorm:"column:total"`
	Videos    int64 `gorm:"column:videos"`
}

func NewStatsService(db *gorm.DB) *StatsService { return &StatsService{db: db, now: time.Now} }

func (s *StatsService) WithContext(ctx context.Context) *StatsService {
	if s == nil {
		return nil
	}
	cp := *s
	cp.db = s.db.WithContext(ctx)
	return &cp
}

func (s *StatsService) imageScope(user models.User) *gorm.DB {
	query := s.db.Model(&models.Image{})
	if user.Role != models.RoleAdmin {
		query = query.Where("user_id = ?", user.ID)
	}
	return query
}

func (s *StatsService) Dashboard(user models.User) (DashboardStats, error) {
	var result DashboardStats
	var err error
	now := s.now()
	today := localDay(now)
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())

	todayClause, todayArgs := timeRangeClause(s.db, today, today.AddDate(0, 0, 1))
	monthClause, monthArgs := timeRangeClause(s.db, month, month.AddDate(0, 1, 0))

	sizeRanges := []struct {
		name     string
		min, max int64
	}{
		{"< 100KB", 0, 100 * 1024},
		{"100KB - 500KB", 100 * 1024, 500 * 1024},
		{"500KB - 1MB", 500 * 1024, 1024 * 1024},
		{"1MB - 5MB", 1024 * 1024, 5 * 1024 * 1024},
		{"5MB - 10MB", 5 * 1024 * 1024, 10 * 1024 * 1024},
		{">= 10MB", 10 * 1024 * 1024, 0},
	}

	videoExpr := "(" + models.VideoSQL + ")"
	selectParts := []string{
		"COALESCE(SUM(CASE WHEN NOT " + videoExpr + " THEN 1 ELSE 0 END), 0) AS total_images",
		"COALESCE(SUM(CASE WHEN " + videoExpr + " THEN 1 ELSE 0 END), 0) AS total_videos",
		"COALESCE(SUM(file_size), 0) AS total_size",
		"COALESCE(SUM(CASE WHEN " + videoExpr + " THEN file_size ELSE 0 END), 0) AS video_size",
		"COALESCE(SUM(CASE WHEN " + todayClause + " THEN 1 ELSE 0 END), 0) AS today_uploads",
		"COALESCE(SUM(CASE WHEN " + videoExpr + " AND " + todayClause + " THEN 1 ELSE 0 END), 0) AS today_video_uploads",
		"COALESCE(SUM(CASE WHEN " + monthClause + " THEN 1 ELSE 0 END), 0) AS month_uploads",
		"COALESCE(SUM(CASE WHEN " + videoExpr + " AND " + monthClause + " THEN 1 ELSE 0 END), 0) AS month_video_uploads",
	}
	selectArgs := make([]any, 0, len(todayArgs)*2+len(monthArgs)*2+len(sizeRanges)*2)
	selectArgs = append(selectArgs, todayArgs...)
	selectArgs = append(selectArgs, todayArgs...)
	selectArgs = append(selectArgs, monthArgs...)
	selectArgs = append(selectArgs, monthArgs...)

	for i, item := range sizeRanges {
		if item.max > 0 {
			selectParts = append(selectParts, fmt.Sprintf("COALESCE(SUM(CASE WHEN file_size >= ? AND file_size < ? THEN 1 ELSE 0 END), 0) AS size_%d", i))
			selectArgs = append(selectArgs, item.min, item.max)
		} else {
			selectParts = append(selectParts, fmt.Sprintf("COALESCE(SUM(CASE WHEN file_size >= ? THEN 1 ELSE 0 END), 0) AS size_%d", i))
			selectArgs = append(selectArgs, item.min)
		}
	}

	var agg dashboardAggregate
	if err := s.imageScope(user).Select(strings.Join(selectParts, ", "), selectArgs...).Scan(&agg).Error; err != nil {
		return result, err
	}

	result.TotalImages = agg.TotalImages
	result.TotalVideos = agg.TotalVideos
	result.TotalSize = agg.TotalSize
	result.VideoSize = agg.VideoSize
	result.ImageSize = agg.TotalSize - agg.VideoSize
	result.TodayUploads = agg.TodayUploads
	result.TodayVideoUploads = agg.TodayVideoUploads
	result.TodayImageUploads = agg.TodayUploads - agg.TodayVideoUploads
	result.MonthUploads = agg.MonthUploads
	result.MonthVideoUploads = agg.MonthVideoUploads
	result.MonthImageUploads = agg.MonthUploads - agg.MonthVideoUploads

	sizeCounts := [6]int64{agg.Size0, agg.Size1, agg.Size2, agg.Size3, agg.Size4, agg.Size5}
	result.SizeDistribution = make([]SizeStat, len(sizeRanges))
	for i, item := range sizeRanges {
		result.SizeDistribution[i] = SizeStat{Range: item.name, Count: sizeCounts[i]}
	}

	var recent []models.Image
	if err := s.imageScope(user).Order("created_at DESC NULLS LAST, id DESC").Limit(10).Find(&recent).Error; err != nil {
		return result, err
	}
	result.RecentImages, err = s.Images().attachMetadata(recent)
	if err != nil {
		return result, err
	}
	result.UploadTrend, err = trend(s.imageScope(user), now, "day", 7)
	if err != nil {
		return result, err
	}
	if err := s.imageScope(user).Select("mime_type format, COUNT(*) count, COALESCE(SUM(file_size), 0) size").Group("mime_type").Scan(&result.FormatStats).Error; err != nil {
		return result, err
	}
	return result, nil
}

// Images returns an image service sharing the same database transaction scope.
func (s *StatsService) Images() *ImageService { return NewImageService(s.db) }

func (s *StatsService) ImageTrend(user models.User, period string) ([]TrendPoint, error) {
	counts := map[string]int{"day": 30, "week": 12, "month": 12, "year": 5}
	return trend(s.imageScope(user), s.now(), period, counts[period])
}

func trend(scope *gorm.DB, now time.Time, period string, count int) ([]TrendPoint, error) {
	if count <= 0 {
		return []TrendPoint{}, nil
	}
	buckets := make([]trendBucket, 0, count)
	result := make([]TrendPoint, 0, count)
	for i := count - 1; i >= 0; i-- {
		var start, end time.Time
		var label string
		switch period {
		case "week":
			day := localDay(now)
			monday := day.AddDate(0, 0, -(int(day.Weekday())+6)%7)
			start = monday.AddDate(0, 0, -i*7)
			end = start.AddDate(0, 0, 7)
			label = start.Format("2006-01-02")
		case "month":
			start = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).AddDate(0, -i, 0)
			end = start.AddDate(0, 1, 0)
			label = start.Format("2006-01")
		case "year":
			value := now.AddDate(-i, 0, 0)
			start = time.Date(value.Year(), time.January, 1, 0, 0, 0, 0, value.Location())
			end = start.AddDate(1, 0, 0)
			label = start.Format("2006")
		default:
			start = localDay(now.AddDate(0, 0, -i))
			end = start.AddDate(0, 0, 1)
			label = start.Format("2006-01-02")
		}
		buckets = append(buckets, trendBucket{start: start, end: end, label: label})
		result = append(result, TrendPoint{Date: label})
	}

	var caseSQL strings.Builder
	caseArgs := make([]any, 0, len(buckets))
	caseSQL.WriteString("CASE")
	for idx, bucket := range buckets {
		clause, arg := timeBeforeClause(scope, bucket.end)
		fmt.Fprintf(&caseSQL, " WHEN %s THEN %d", clause, idx)
		caseArgs = append(caseArgs, arg)
	}
	caseSQL.WriteString(" ELSE -1 END")

	rangeClause, rangeArgs := timeRangeClause(scope, buckets[0].start, buckets[len(buckets)-1].end)
	selectSQL := fmt.Sprintf(
		"%s AS bucket_idx, COUNT(*) AS total, COALESCE(SUM(CASE WHEN (%s) THEN 1 ELSE 0 END), 0) AS videos",
		caseSQL.String(),
		models.VideoSQL,
	)

	var rows []trendRow
	if err := scope.Session(&gorm.Session{}).
		Select(selectSQL, caseArgs...).
		Where(rangeClause, rangeArgs...).
		Group("bucket_idx").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.BucketIdx >= 0 && row.BucketIdx < len(result) {
			result[row.BucketIdx].Count = row.Total
			result[row.BucketIdx].VideoCount = row.Videos
			result[row.BucketIdx].ImageCount = row.Total - row.Videos
		}
	}
	return result, nil
}

func localDay(value time.Time) time.Time {
	return time.Date(value.Year(), value.Month(), value.Day(), 0, 0, 0, 0, value.Location())
}

func timeRangeClause(db *gorm.DB, start, end time.Time) (string, []any) {
	if db.Dialector.Name() == "sqlite" {
		return "julianday(created_at) >= julianday(?) AND julianday(created_at) < julianday(?)",
			[]any{start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano)}
	}
	return "created_at >= ? AND created_at < ?", []any{start.UTC(), end.UTC()}
}

func timeBeforeClause(db *gorm.DB, end time.Time) (string, any) {
	if db.Dialector.Name() == "sqlite" {
		return "julianday(created_at) < julianday(?)", end.UTC().Format(time.RFC3339Nano)
	}
	return "created_at < ?", end.UTC()
}

func countBetween(scope *gorm.DB, start, end time.Time) (int64, error) {
	var count int64
	clause, args := timeRangeClause(scope, start, end)
	err := scope.Session(&gorm.Session{}).Where(clause, args...).Count(&count).Error
	return count, err
}
