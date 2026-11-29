package dashboard

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tianshu/internal/platform/database"
	"tianshu/internal/shared/apperr"
)

const (
	defaultRangeDays   = 7
	defaultRecentLimit = int32(8)
	utcDateLayout      = "2006-01-02"
)

// Service computes read-only dashboard overview metrics from PostgreSQL.
type Service struct {
	store       store
	tx          ReadTxRunner
	now         func() time.Time
	recentLimit int32
}

// NewService creates a dashboard Service backed by PostgreSQL.
func NewService(pool *pgxpool.Pool, deps ...ServiceDeps) *Service {
	var d ServiceDeps
	if len(deps) > 0 {
		d = deps[0]
	}
	if d.Tx == nil && pool != nil {
		d.Tx = database.NewTxManager(pool)
	}
	return newServiceWithStore(newStore(pool), d.Tx)
}

func newServiceWithStore(st store, tx ReadTxRunner) *Service {
	return &Service{
		store:       st,
		tx:          tx,
		now:         time.Now,
		recentLimit: defaultRecentLimit,
	}
}

// Summary aggregates user, role, file, session, trend, and recent activity metrics.
func (s *Service) Summary(ctx context.Context, input SummaryInput) (Summary, error) {
	days := defaultRangeDays
	if input.Days != nil {
		days = *input.Days
	}
	if !isAllowedRangeDays(days) {
		return Summary{}, invalidDaysError()
	}

	now := s.now().UTC()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	rangeStart := todayStart.AddDate(0, 0, -(days - 1))
	rangeEnd := todayStart.AddDate(0, 0, 1)
	newUsersSince := now.AddDate(0, 0, -defaultRangeDays)

	var (
		userStats      UserStats
		roleStats      RoleStats
		fileStats      FileStats
		activeSessions int64
		rawTrend       []DailyActivityPoint
		recent         []RecentActivityItem
	)

	if s.tx == nil {
		return Summary{}, apperr.Internal(errors.New("dashboard service: read tx runner not configured"))
	}

	err := s.tx.WithinReadTx(ctx, func(txCtx context.Context) error {
		var err error
		userStats, err = s.store.GetUserStats(txCtx, newUsersSince)
		if err != nil {
			return apperr.Internal(fmt.Errorf("load dashboard user stats: %w", err))
		}

		roleStats, err = s.store.GetRoleStats(txCtx)
		if err != nil {
			return apperr.Internal(fmt.Errorf("load dashboard role stats: %w", err))
		}

		fileStats, err = s.store.GetFileStats(txCtx)
		if err != nil {
			return apperr.Internal(fmt.Errorf("load dashboard file stats: %w", err))
		}

		activeSessions, err = s.store.CountActiveSessions(txCtx, now)
		if err != nil {
			return apperr.Internal(fmt.Errorf("load dashboard active sessions: %w", err))
		}

		rawTrend, err = s.store.ListDailyAuditActivity(txCtx, rangeStart, rangeEnd)
		if err != nil {
			return apperr.Internal(fmt.Errorf("load dashboard activity trend: %w", err))
		}

		recent, err = s.store.ListRecentAuditActivity(txCtx, s.recentLimit)
		if err != nil {
			return apperr.Internal(fmt.Errorf("load dashboard recent activity: %w", err))
		}
		return nil
	})
	if err != nil {
		if appErr, ok := apperr.As(err); ok {
			return Summary{}, appErr
		}
		return Summary{}, apperr.Internal(fmt.Errorf("load dashboard summary snapshot: %w", err))
	}
	if recent == nil {
		recent = []RecentActivityItem{}
	}

	trend, auditStats := buildContinuousTrend(rangeStart, days, rawTrend)

	return Summary{
		GeneratedAt:    now,
		RangeDays:      days,
		Users:          userStats,
		Roles:          roleStats,
		Files:          fileStats,
		Sessions:       SessionStats{Active: activeSessions},
		Audit:          auditStats,
		ActivityTrend:  trend,
		RecentActivity: recent,
	}, nil
}

func isAllowedRangeDays(days int) bool {
	return days == 7 || days == 14 || days == 30
}

func buildContinuousTrend(
	rangeStart time.Time,
	days int,
	raw []DailyActivityPoint,
) ([]DailyActivityPoint, AuditStats) {
	byDate := make(map[string]DailyActivityPoint, len(raw))
	for _, point := range raw {
		byDate[point.Date] = point
	}

	trend := make([]DailyActivityPoint, 0, days)
	var stats AuditStats
	for i := range days {
		dateKey := rangeStart.AddDate(0, 0, i).Format(utcDateLayout)
		point := byDate[dateKey]
		point.Date = dateKey
		trend = append(trend, point)

		stats.LoginsInRange += point.Logins
		stats.FailuresInRange += point.Failures
		stats.TotalInRange += point.Logins + point.Operations + point.Failures
	}
	return trend, stats
}
