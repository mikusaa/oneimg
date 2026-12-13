package services

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"oneimg/backend/models"

	"gorm.io/gorm"
)

func attachQueryCounter(t *testing.T, db *gorm.DB) *atomic.Int64 {
	t.Helper()
	var counter atomic.Int64
	name := fmt.Sprintf("test:count_queries_%d", time.Now().UnixNano())
	if err := db.Callback().Query().Before("gorm:query").Register(name+"_q", func(_ *gorm.DB) {
		counter.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Row().Before("gorm:row").Register(name+"_row", func(_ *gorm.DB) {
		counter.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Raw().Before("gorm:raw").Register(name+"_r", func(_ *gorm.DB) {
		counter.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Callback().Query().Remove(name + "_q")
		_ = db.Callback().Row().Remove(name + "_row")
		_ = db.Callback().Raw().Remove(name + "_r")
	})
	return &counter
}

func TestDashboardAndTrendEquivalenceAndQueryCount(t *testing.T) {
	db := newServiceTestDB(t)
	if err := db.Create(&models.Settings{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Buckets{Id: 1, Name: "local", Type: "default", Config: map[string]any{}}).Error; err != nil {
		t.Fatal(err)
	}
	admin := createServiceTestUser(t, db, "stats-admin", "password", models.RoleAdmin)
	alice := createServiceTestUser(t, db, "stats-alice", "password", models.RoleUser)
	bob := createServiceTestUser(t, db, "stats-bob", "password", models.RoleUser)
	emptyUser := createServiceTestUser(t, db, "stats-empty", "password", models.RoleUser)

	tag := models.Tags{Name: "featured"}
	if err := db.Create(&tag).Error; err != nil {
		t.Fatal(err)
	}

	// Choose a timezone with DST and a date in March 2024 so the 30-day window
	// crosses the 23-hour spring-forward day (2024-03-10 in America/New_York).
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2024, 3, 20, 15, 30, 0, 0, loc)
	todayStart := localDay(now)
	dstSpringDay := time.Date(2024, 3, 10, 0, 0, 0, 0, loc)
	dstSpringEnd := dstSpringDay.AddDate(0, 0, 1) // 23 hours later

	const (
		sz0 = 50 * 1024        // < 100KB
		sz1 = 100 * 1024       // 100KB - 500KB (exact lower bound)
		sz2 = 600 * 1024       // 500KB - 1MB
		sz3 = 2 * 1024 * 1024  // 1MB - 5MB
		sz4 = 5 * 1024 * 1024  // 5MB - 10MB (exact lower bound)
		sz5 = 12 * 1024 * 1024 // >= 10MB
	)

	// Mixed timezone offset representing an instant inside todayStart..todayStart+1d
	shanghai := time.FixedZone("Asia/Shanghai", 8*3600)
	todayInShanghai := todayStart.Add(2 * time.Hour).In(shanghai)

	records := []models.Image{
		// Today: alice image (<100KB), alice video (100KB-500KB), bob image in +08:00 (500KB-1MB)
		{FileName: "today-img.png", Url: "/u/1.png", FileSize: sz0, MimeType: "image/png", BucketId: 1, UserId: alice.ID, CreatedAt: now},
		{FileName: "today-vid.mp4", Url: "/u/2.mp4", FileSize: sz1, MimeType: "video/mp4", BucketId: 1, UserId: alice.ID, CreatedAt: todayStart},
		{FileName: "today-bob.jpg", Url: "/u/3.jpg", FileSize: sz2, MimeType: "image/jpeg", BucketId: 1, UserId: bob.ID, CreatedAt: todayInShanghai},
		// Earlier this month (on 23-hour DST spring-forward day, 1s before midnight): alice video (1MB-5MB)
		{FileName: "dst-vid.webm", Url: "/u/4.webm", FileSize: sz3, MimeType: "video/webm", BucketId: 1, UserId: alice.ID, CreatedAt: dstSpringEnd.Add(-time.Second)},
		// Last 30 days, previous month (2024-02-28): bob legacy empty-MIME image (5MB-10MB)
		{FileName: "feb-legacy.png", Url: "/u/5.png", FileSize: sz4, MimeType: "", BucketId: 1, UserId: bob.ID, CreatedAt: time.Date(2024, 2, 28, 18, 0, 0, 0, loc)},
		// Older (last year, 2023-06-15): alice image (>=10MB)
		{FileName: "old-big.png", Url: "/u/6.png", FileSize: sz5, MimeType: "image/png", BucketId: 1, UserId: alice.ID, CreatedAt: time.Date(2023, 6, 15, 10, 0, 0, 0, loc)},
		// NULL created_at row: counts in totals/sizes/formats, never in today/month/trends
		{FileName: "null-time.png", Url: "/u/7.png", FileSize: sz0, MimeType: "image/png", BucketId: 1, UserId: alice.ID},
	}
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&records[6]).UpdateColumn("created_at", nil).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.ImageToTags{ImageId: records[0].Id, TagId: tag.Id}).Error; err != nil {
		t.Fatal(err)
	}

	service := NewStatsService(db)
	service.now = func() time.Time { return now }

	counter := attachQueryCounter(t, db)

	// 1. Admin Dashboard: verify exact numbers and query count <= 10.
	counter.Store(0)
	adminDash, err := service.Dashboard(admin)
	if err != nil {
		t.Fatal(err)
	}
	adminQueries := counter.Load()
	if adminQueries == 0 || adminQueries > 10 {
		t.Fatalf("admin Dashboard issued %d queries, want 1..10", adminQueries)
	}

	wantImageSize := int64(sz0 + sz2 + sz4 + sz5 + sz0)
	wantVideoSize := int64(sz1 + sz3)
	if adminDash.TotalImages != 5 || adminDash.TotalVideos != 2 ||
		adminDash.ImageSize != wantImageSize || adminDash.VideoSize != wantVideoSize ||
		adminDash.TotalSize != wantImageSize+wantVideoSize ||
		adminDash.TodayUploads != 3 || adminDash.TodayImageUploads != 2 || adminDash.TodayVideoUploads != 1 ||
		adminDash.MonthUploads != 4 || adminDash.MonthImageUploads != 2 || adminDash.MonthVideoUploads != 2 {
		t.Fatalf("unexpected admin dashboard totals: %+v", adminDash)
	}

	wantSizes := []SizeStat{
		{"< 100KB", 2},
		{"100KB - 500KB", 1},
		{"500KB - 1MB", 1},
		{"1MB - 5MB", 1},
		{"5MB - 10MB", 1},
		{">= 10MB", 1},
	}
	if len(adminDash.SizeDistribution) != len(wantSizes) {
		t.Fatalf("size distribution len = %d, want %d", len(adminDash.SizeDistribution), len(wantSizes))
	}
	for i, want := range wantSizes {
		if adminDash.SizeDistribution[i] != want {
			t.Fatalf("size[%d] = %+v, want %+v", i, adminDash.SizeDistribution[i], want)
		}
	}

	formatMap := make(map[string]FormatStat, len(adminDash.FormatStats))
	for _, f := range adminDash.FormatStats {
		formatMap[f.Format] = f
	}
	if formatMap["image/png"] != (FormatStat{Format: "image/png", Count: 3, Size: sz0 + sz5 + sz0}) ||
		formatMap["image/jpeg"] != (FormatStat{Format: "image/jpeg", Count: 1, Size: sz2}) ||
		formatMap["video/mp4"] != (FormatStat{Format: "video/mp4", Count: 1, Size: sz1}) ||
		formatMap["video/webm"] != (FormatStat{Format: "video/webm", Count: 1, Size: sz3}) ||
		formatMap[""] != (FormatStat{Format: "", Count: 1, Size: sz4}) {
		t.Fatalf("unexpected format stats: %+v", formatMap)
	}

	if len(adminDash.RecentImages) != 7 || adminDash.RecentImages[0].Image.Id != records[0].Id || len(adminDash.RecentImages[0].Tags) != 1 {
		t.Fatalf("unexpected recent images: len=%d first=%+v", len(adminDash.RecentImages), adminDash.RecentImages[0])
	}
	if len(adminDash.UploadTrend) != 7 {
		t.Fatalf("dashboard upload trend len = %d, want 7", len(adminDash.UploadTrend))
	}
	lastDay := adminDash.UploadTrend[6]
	if lastDay.Date != "2024-03-20" || lastDay.Count != 3 || lastDay.ImageCount != 2 || lastDay.VideoCount != 1 {
		t.Fatalf("unexpected dashboard last trend day: %+v", lastDay)
	}

	// 2. Non-admin (alice) Dashboard: verify user scoping and query count <= 10.
	counter.Store(0)
	aliceDash, err := service.Dashboard(alice)
	if err != nil {
		t.Fatal(err)
	}
	if q := counter.Load(); q > 10 {
		t.Fatalf("alice Dashboard issued %d queries, want <= 10", q)
	}
	if aliceDash.TotalImages != 3 || aliceDash.TotalVideos != 2 ||
		aliceDash.ImageSize != sz0+sz5+sz0 || aliceDash.VideoSize != sz1+sz3 ||
		aliceDash.TodayUploads != 2 || aliceDash.TodayImageUploads != 1 || aliceDash.TodayVideoUploads != 1 ||
		aliceDash.MonthUploads != 3 || aliceDash.MonthImageUploads != 1 || aliceDash.MonthVideoUploads != 2 {
		t.Fatalf("unexpected alice dashboard: %+v", aliceDash)
	}

	// 3. Empty user Dashboard: attachMetadata emits 0 queries (total 4 queries).
	counter.Store(0)
	emptyDash, err := service.Dashboard(emptyUser)
	if err != nil {
		t.Fatal(err)
	}
	if q := counter.Load(); q != 4 {
		t.Fatalf("empty user Dashboard issued %d queries, want 4", q)
	}
	if emptyDash.TotalImages != 0 || emptyDash.TotalVideos != 0 || emptyDash.TotalSize != 0 || len(emptyDash.RecentImages) != 0 {
		t.Fatalf("unexpected empty user dashboard: %+v", emptyDash)
	}

	// 4. ImageTrend("day"): 30 buckets, exactly 1 SQL query, DST day accurately bucketed.
	counter.Store(0)
	dayTrend, err := service.ImageTrend(admin, "day")
	if err != nil {
		t.Fatal(err)
	}
	if q := counter.Load(); q != 1 {
		t.Fatalf("ImageTrend(day) issued %d queries, want 1", q)
	}
	if len(dayTrend) != 30 {
		t.Fatalf("day trend len = %d, want 30", len(dayTrend))
	}
	byDate := make(map[string]TrendPoint, len(dayTrend))
	for _, pt := range dayTrend {
		byDate[pt.Date] = pt
	}
	if byDate["2024-03-20"] != (TrendPoint{Date: "2024-03-20", Count: 3, ImageCount: 2, VideoCount: 1}) {
		t.Fatalf("day trend 2024-03-20 = %+v", byDate["2024-03-20"])
	}
	if byDate["2024-03-10"] != (TrendPoint{Date: "2024-03-10", Count: 1, ImageCount: 0, VideoCount: 1}) {
		t.Fatalf("day trend DST 2024-03-10 = %+v", byDate["2024-03-10"])
	}
	if byDate["2024-02-28"] != (TrendPoint{Date: "2024-02-28", Count: 1, ImageCount: 1, VideoCount: 0}) {
		t.Fatalf("day trend 2024-02-28 = %+v", byDate["2024-02-28"])
	}
	var daySum int64
	for _, pt := range dayTrend {
		daySum += pt.Count
	}
	if daySum != 5 {
		t.Fatalf("day trend total = %d, want 5 (old 2023 and NULL excluded)", daySum)
	}

	// Non-admin day trend also issues 1 query and respects user scope.
	counter.Store(0)
	aliceDayTrend, err := service.ImageTrend(alice, "day")
	if err != nil {
		t.Fatal(err)
	}
	if q := counter.Load(); q != 1 {
		t.Fatalf("alice ImageTrend(day) issued %d queries, want 1", q)
	}
	var aliceDaySum int64
	for _, pt := range aliceDayTrend {
		aliceDaySum += pt.Count
	}
	if aliceDaySum != 3 {
		t.Fatalf("alice day trend total = %d, want 3", aliceDaySum)
	}

	// 5. ImageTrend for week, month, year: each issues exactly 1 query with accurate totals.
	for _, tc := range []struct {
		period    string
		wantLen   int
		wantSum   int64
		wantLabel string
		wantPt    TrendPoint
	}{
		{"week", 12, 5, "2024-03-18", TrendPoint{Date: "2024-03-18", Count: 3, ImageCount: 2, VideoCount: 1}},
		{"month", 12, 6, "2024-03", TrendPoint{Date: "2024-03", Count: 4, ImageCount: 2, VideoCount: 2}},
		{"year", 5, 6, "2023", TrendPoint{Date: "2023", Count: 1, ImageCount: 1, VideoCount: 0}},
	} {
		counter.Store(0)
		pts, err := service.ImageTrend(admin, tc.period)
		if err != nil {
			t.Fatalf("ImageTrend(%s) failed: %v", tc.period, err)
		}
		if q := counter.Load(); q != 1 {
			t.Fatalf("ImageTrend(%s) issued %d queries, want 1", tc.period, q)
		}
		if len(pts) != tc.wantLen {
			t.Fatalf("ImageTrend(%s) len = %d, want %d", tc.period, len(pts), tc.wantLen)
		}
		var sum int64
		var found bool
		for _, pt := range pts {
			sum += pt.Count
			if pt.Date == tc.wantLabel {
				found = true
				if pt != tc.wantPt {
					t.Fatalf("ImageTrend(%s)[%s] = %+v, want %+v", tc.period, tc.wantLabel, pt, tc.wantPt)
				}
			}
		}
		if !found || sum != tc.wantSum {
			t.Fatalf("ImageTrend(%s) sum=%d (want %d) found=%v", tc.period, sum, tc.wantSum, found)
		}
	}

	// 6. Verify 25-hour fall-back DST day (2024-11-03 in America/New_York) in ImageTrend("day").
	dstFallDay := time.Date(2024, 11, 3, 0, 0, 0, 0, loc)
	dstFallEnd := dstFallDay.AddDate(0, 0, 1) // 25 hours later
	fallImg := models.Image{
		FileName:  "dst-fall.png",
		Url:       "/u/dst-fall.png",
		FileSize:  sz0,
		MimeType:  "image/png",
		BucketId:  1,
		UserId:    alice.ID,
		CreatedAt: dstFallEnd.Add(-time.Second),
	}
	if err := db.Create(&fallImg).Error; err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return time.Date(2024, 11, 5, 12, 0, 0, 0, loc) }
	counter.Store(0)
	fallTrend, err := service.ImageTrend(admin, "day")
	if err != nil {
		t.Fatal(err)
	}
	if q := counter.Load(); q != 1 {
		t.Fatalf("fall DST ImageTrend(day) issued %d queries, want 1", q)
	}
	var fallHit bool
	for _, pt := range fallTrend {
		if pt.Date == "2024-11-03" {
			fallHit = true
			if pt.Count != 1 || pt.ImageCount != 1 || pt.VideoCount != 0 {
				t.Fatalf("fall DST day 2024-11-03 = %+v, want count=1 image=1 video=0", pt)
			}
		} else if pt.Count != 0 {
			t.Fatalf("unexpected non-zero bucket around fall DST: %+v", pt)
		}
	}
	if !fallHit {
		t.Fatal("fall DST day 2024-11-03 missing from 30-day trend")
	}
}
