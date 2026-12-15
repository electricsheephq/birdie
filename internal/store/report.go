package store

import (
	"cmp"
	"context"
	"database/sql"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"birdie/internal/bus"
)

// InboxReport contains one metadata summary per recipient.
type InboxReport struct {
	Since      time.Time         `json:"since"`
	Until      time.Time         `json:"until"`
	Recipients []RecipientReport `json:"recipients"`
}

type RecipientReport struct {
	Recipient      string                   `json:"recipient"`
	Total          int                      `json:"total"`
	ExcludedSelf   int                      `json:"excluded_self"`
	ExcludedSystem int                      `json:"excluded_system"`
	Sections       map[string][]ReportCount `json:"sections"`
	Answered       ReportCount              `json:"answered"`
	NotAnswered    int                      `json:"not_answered"`
	DeliveryWakes  int                      `json:"delivery_wakes"`
	BackToBack     int                      `json:"back_to_back"`
	// Self-addressed mail between two different sessions of the recipient (part of ExcludedSelf),
	// summarized by session in the between_sessions sections.
	BetweenSessions int `json:"between_sessions,omitempty"`
}

type ReportCount struct {
	Name     string          `json:"name"`
	Count    int             `json:"count"`
	Eligible *int            `json:"eligible,omitempty"`
	Share    *ReportFraction `json:"share,omitempty"`
	Pending  *int            `json:"pending,omitempty"`
	Replied  *int            `json:"replied,omitempty"`
	Holding  *ReportHold     `json:"holding,omitempty"`
	Sessions []ReportCount   `json:"sessions,omitempty"`
	// For a sender: its mail by priority, and the deliveries (30-second buckets) it had mail in.
	// A bucket counts for every sender with mail in it; Alone counts those with no other sender's mail.
	Priorities []ReportCount `json:"priorities,omitempty"`
	Deliveries *int          `json:"deliveries,omitempty"`
	Alone      *int          `json:"alone,omitempty"`
}

type ReportHold struct {
	Released   int      `json:"released"`
	Held       int      `json:"held"`
	Delivered  int      `json:"delivered"`
	AvgMinutes *float64 `json:"avg_minutes"`
	MaxMinutes *float64 `json:"max_minutes"`
}

// Only aggregates leave SQLite. Thread context may lie outside the window.
const reportQuery = `
WITH window AS MATERIALIZED (
  SELECT seq, recipient, sender = recipient AS self, sender IN (?1, ?2) AS system
  FROM messages WHERE created_at >= ?3 AND created_at < ?4 AND (?5 = '' OR recipient = ?5)
), recipients AS (SELECT recipient FROM window UNION SELECT ?5 WHERE ?5 <> ''),
mail AS MATERIALIZED (
  SELECT m.recipient, m.sender, COALESCE(NULLIF(s.name, ''), '(no session)') AS session,
         COALESCE(NULLIF(json_extract(m.meta, '$.kind'), ''), 'none') AS kind,
         json_extract(m.meta, '$.route') AS route,
         json_extract(m.meta, '$.kind_source') AS kind_source,
         json_extract(m.meta, '$.kind_warning') AS kind_warning,
         CASE m.priority WHEN 0 THEN 'p0' WHEN 1 THEN 'p1' WHEN 3 THEN 'p3' ELSE 'unranked' END AS priority,
         CASE WHEN m.in_reply_to <> '' AND parent.sender = m.recipient THEN 'reply_to_recipient'
              WHEN m.in_reply_to <> '' THEN 'reply_other'
              WHEN m.thread_id = 'thr_' || substr(m.id, 5) THEN 'new_thread' ELSE 'thread_followup' END AS shape,
         CASE WHEN ` + contentSize + ` < 200 THEN 'under 200 B' WHEN ` + contentSize + ` < 1024 THEN 'under 1 KB'
              WHEN ` + contentSize + ` < 4096 THEN 'under 4 KB' ELSE '4 KB or more' END AS size,
         m.status = 'replied' AS replied, m.delivered_at AS delivered, m.release_id > 0 AS released,
         m.held_at > 0 AS held, (m.delivered_at - m.created_at) / 60000.0 AS minutes,
         m.sender = (SELECT prev.sender FROM messages prev WHERE prev.thread_id = m.thread_id
           AND prev.seq < m.seq AND (prev.sender = m.recipient OR prev.recipient = m.recipient)
           AND prev.sender NOT IN (?1, ?2) AND prev.sender <> prev.recipient
           ORDER BY prev.seq DESC LIMIT 1) AS back_to_back,
         CASE WHEN m.status IN ('delivered', 'replied') THEN m.delivered_at + 86400000 <= ?6 END AS window_closed,
         m.status = 'delivered' AND m.delivered_at IS NOT NULL AND NOT EXISTS (
           SELECT 1 FROM messages action WHERE action.thread_id = m.thread_id AND action.sender = m.recipient
             AND action.created_at > m.delivered_at AND action.created_at <= m.delivered_at + 86400000) AS no_action
  FROM window w JOIN messages m USING (seq)
  LEFT JOIN sessions s ON s.agent = m.sender AND s.id = NULLIF(m.from_session, '')
  LEFT JOIN messages parent ON parent.id = NULLIF(m.in_reply_to, '')
  WHERE NOT w.self AND NOT w.system
), dimensions(section, name) AS (
  VALUES ('priority','p0'), ('priority','p1'), ('priority','p3'), ('priority','unranked'),
         ('shape','reply_to_recipient'), ('shape','reply_other'), ('shape','new_thread'), ('shape','thread_followup'),
         ('size','under 200 B'), ('size','under 1 KB'), ('size','under 4 KB'), ('size','4 KB or more')
), bins AS (
  SELECT recipient, 'priority' AS section, priority AS name, count(*) AS n, sum(released) AS a,
         sum(held) AS b, count(delivered) AS c, avg(minutes) AS avg, max(minutes) AS max FROM mail GROUP BY recipient, priority
  UNION ALL SELECT recipient, 'shape', shape, count(*), sum(replied), 0, 0, NULL, NULL FROM mail GROUP BY recipient, shape
  UNION ALL SELECT recipient, 'size', size, count(*), 0, 0, 0, NULL, NULL FROM mail GROUP BY recipient, size
), shadow AS (
  SELECT * FROM mail WHERE route IN ('now', 'turn', 'digest', 'stored') AND kind_source IN ('sender', 'prefix', 'none')
), received AS MATERIALIZED (
  -- Every delivered row to the recipient, with the session that took it (taken_by; to_session if the claim
  -- left none). A session's mail to itself doesn't count as another party's.
  SELECT DISTINCT m.recipient, m.sender, w.self,
         CASE WHEN w.self THEN COALESCE(NULLIF(s.name, ''), m.from_session) ELSE '' END AS from_name,
         COALESCE(NULLIF(m.taken_by, ''), m.to_session) AS at_session,
         (m.delivered_at - ((m.delivered_at % 30000 + 30000) % 30000)) / 30000 AS bucket
  FROM window w JOIN messages m USING (seq)
  LEFT JOIN sessions s ON s.agent = m.sender AND s.id = m.from_session
  WHERE NOT w.system AND m.delivered_at IS NOT NULL
    AND NOT (w.self AND m.from_session <> '' AND m.from_session = COALESCE(NULLIF(m.taken_by, ''), m.to_session))
), wake_buckets AS MATERIALIZED (
  SELECT DISTINCT recipient, sender, (delivered - ((delivered % 30000 + 30000) % 30000)) / 30000 AS bucket
  FROM mail WHERE delivered IS NOT NULL
), sender_wakes AS (
  -- Alone: no other sender's mail, the recipient's own sessions included, reached the recipient in the bucket.
  SELECT w.recipient, w.sender, w.bucket, NOT EXISTS (SELECT 1 FROM received o
    WHERE o.recipient = w.recipient AND o.bucket = w.bucket AND o.sender <> w.sender) AS alone
  FROM wake_buckets w
), peers AS MATERIALIZED (
  SELECT recipient, from_name, at_session, COALESCE(NULLIF(t.name, ''), at_session) AS to_name, priority, bucket FROM (
    SELECT m.recipient, COALESCE(NULLIF(s.name, ''), m.from_session) AS from_name, m.from_session,
           COALESCE(NULLIF(m.taken_by, ''), m.to_session) AS at_session,
           CASE m.priority WHEN 0 THEN 'p0' WHEN 1 THEN 'p1' WHEN 3 THEN 'p3' ELSE 'unranked' END AS priority,
           (m.delivered_at - ((m.delivered_at % 30000 + 30000) % 30000)) / 30000 AS bucket
    FROM window w JOIN messages m USING (seq)
    LEFT JOIN sessions s ON s.agent = m.sender AND s.id = m.from_session
    WHERE w.self AND NOT w.system) p
  LEFT JOIN sessions t ON t.agent = p.recipient AND t.id = p.at_session
  WHERE p.from_session <> '' AND p.at_session <> '' AND p.from_session <> p.at_session
), peer_wakes AS (
  -- Sessions sharing a name count as one sender; alone means no other party's mail reached that receiving session.
  SELECT p.recipient, p.from_name, NOT EXISTS (SELECT 1 FROM received o
    WHERE o.recipient = p.recipient AND o.at_session = p.at_session AND o.bucket = p.bucket
      AND NOT (o.self AND o.from_name = p.from_name)) AS alone
  FROM (SELECT DISTINCT recipient, from_name, at_session, bucket FROM peers WHERE bucket IS NOT NULL) p
), stats(recipient, section, name, detail, n, a, b, c, avg, max) AS (
  SELECT r.recipient, 'header', '', '', 0, coalesce(sum(w.self), 0), coalesce(sum(w.system), 0),
    (SELECT count(*) FROM peers p WHERE p.recipient = r.recipient), NULL, NULL
    FROM recipients r LEFT JOIN window w ON w.recipient = r.recipient GROUP BY r.recipient
  UNION ALL SELECT recipient, 'summary', '', '', count(*), sum(replied),
    count(DISTINCT (delivered - ((delivered % 30000 + 30000) % 30000)) / 30000), coalesce(sum(back_to_back), 0), NULL, NULL
    FROM mail GROUP BY recipient
  UNION ALL SELECT r.recipient, d.section, d.name, '', coalesce(b.n, 0), coalesce(b.a, 0), coalesce(b.b, 0),
    coalesce(b.c, 0), b.avg, b.max FROM recipients r CROSS JOIN dimensions d
    LEFT JOIN bins b ON b.recipient = r.recipient AND b.section = d.section AND b.name = d.name
  UNION ALL SELECT recipient, 'kind', kind, '', count(*), 0, 0, 0, NULL, NULL FROM mail GROUP BY recipient, kind
  UNION ALL SELECT recipient, 'route', route, '', count(*), 0, 0, 0, NULL, NULL
    FROM shadow GROUP BY recipient, route
  UNION ALL SELECT recipient, 'kind_source', kind_source, '', count(*), 0, 0, 0, NULL, NULL
    FROM shadow GROUP BY recipient, kind_source
  UNION ALL SELECT recipient, 'kind_warning', kind_warning, '', count(*), 0, 0, 0, NULL, NULL
    FROM shadow WHERE kind_warning IN ('result_not_answer', 'ack_asks', 'missing', 'invalid') GROUP BY recipient, kind_warning
  UNION ALL SELECT recipient, 'sender', sender, session, count(*), 0, 0, 0, NULL, NULL FROM mail GROUP BY recipient, sender, session
  UNION ALL SELECT recipient, 'sender_priority', sender, priority, count(*), 0, 0, 0, NULL, NULL
    FROM mail GROUP BY recipient, sender, priority
  UNION ALL SELECT recipient, 'sender_wakes', sender, '', count(*), coalesce(sum(alone), 0), 0, 0, NULL, NULL
    FROM sender_wakes GROUP BY recipient, sender
  UNION ALL SELECT recipient, 'peer_priority', from_name, priority, count(*), 0, 0, 0, NULL, NULL
    FROM peers GROUP BY recipient, from_name, priority
  UNION ALL SELECT recipient, 'peer_wakes', from_name, '', count(*), coalesce(sum(alone), 0), 0, 0, NULL, NULL
    FROM peer_wakes GROUP BY recipient, from_name
  UNION ALL SELECT recipient, 'peer_to', to_name, '', count(*), 0, 0, 0, NULL, NULL FROM peers GROUP BY recipient, to_name
  UNION ALL SELECT recipient, 'no_action_by_sender', sender, '', count(*) FILTER (WHERE window_closed AND no_action),
    count(*) FILTER (WHERE window_closed), count(*) FILTER (WHERE NOT window_closed), 0, NULL, NULL FROM mail GROUP BY recipient, sender
  UNION ALL SELECT recipient, 'no_action_by_kind', kind, '', count(*) FILTER (WHERE window_closed AND no_action),
    count(*) FILTER (WHERE window_closed), count(*) FILTER (WHERE NOT window_closed), 0, NULL, NULL FROM mail GROUP BY recipient, kind
)
SELECT * FROM stats ORDER BY recipient,
  CASE section WHEN 'header' THEN 0 WHEN 'summary' THEN 1 ELSE 2 END, section,
  CASE WHEN section = 'size' THEN CASE name WHEN 'under 200 B' THEN 0 WHEN 'under 1 KB' THEN 1 WHEN 'under 4 KB' THEN 2 ELSE 3 END
       ELSE -n END, name, detail`

func openReportDB(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	uri := (&url.URL{Path: filepath.ToSlash(abs)}).EscapedPath()
	return sql.Open("sqlite", "file:"+uri+"?mode=ro&_pragma=busy_timeout(5000)")
}

// ReadInboxReport summarizes the interval without running store migrations.
func ReadInboxReport(ctx context.Context, path, recipient string, since, until, now time.Time) (InboxReport, error) {
	report := InboxReport{since.UTC(), until.UTC(), []RecipientReport{}}
	db, err := openReportDB(path)
	if err != nil {
		return report, err
	}
	defer db.Close()

	// Each integer timestamp is compared to the first millisecond at or after the boundary.
	const roundUp = time.Millisecond - time.Nanosecond
	rows, err := db.QueryContext(ctx, reportQuery, bus.SystemSender, bus.LegacySystemSender,
		since.Add(roundUp).UnixMilli(), until.Add(roundUp).UnixMilli(), recipient, now.UnixMilli())
	if err != nil {
		return report, err
	}
	defer rows.Close()
	var r RecipientReport
	var senders, peers map[string]*ReportCount
	for rows.Next() {
		var to, section, name, detail string
		var n, a, b, c int
		var avg, maxMinutes *float64
		if err := rows.Scan(&to, &section, &name, &detail, &n, &a, &b, &c, &avg, &maxMinutes); err != nil {
			return report, err
		}
		count := ReportCount{Name: name, Count: n}
		switch section {
		case "header":
			if senders != nil {
				report.Recipients = append(report.Recipients, finishReportRecipient(r, senders, peers))
			}
			r = RecipientReport{Recipient: to, ExcludedSelf: a, ExcludedSystem: b, BetweenSessions: c,
				Sections: map[string][]ReportCount{"kind": {}, "no_action_by_sender": {}, "no_action_by_kind": {}}}
			senders, peers = make(map[string]*ReportCount), make(map[string]*ReportCount)
			continue
		case "summary":
			r.Total, r.Answered.Count, r.DeliveryWakes, r.BackToBack = n, a, b, c
			continue
		case "priority":
			count.Share, count.Holding = reportShare(n, r.Total), &ReportHold{a, b, c, avg, maxMinutes}
		case "sender", "sender_priority", "sender_wakes", "peer_priority", "peer_wakes":
			group := senders
			if section == "peer_priority" || section == "peer_wakes" {
				group = peers
			}
			if group[name] == nil {
				group[name] = &ReportCount{Name: name}
			}
			sender := group[name]
			switch section {
			case "sender":
				sender.Count += n
				sender.Sessions = append(sender.Sessions, ReportCount{Name: detail, Count: n})
			case "sender_priority", "peer_priority":
				sender.Priorities = append(sender.Priorities, ReportCount{Name: detail, Count: n})
				if section == "peer_priority" {
					sender.Count += n
				}
			default:
				deliveries, alone := n, a
				sender.Deliveries, sender.Alone = &deliveries, &alone
			}
			continue
		case "shape":
			count.Replied = &a
		case "no_action_by_sender", "no_action_by_kind":
			count.Eligible, count.Pending = &a, &b
			if a > 0 { // no share until a delivery's 24 hours are over
				count.Share = reportShare(n, a)
			}
		}
		r.Sections[section] = append(r.Sections[section], count)
	}
	if senders != nil {
		report.Recipients = append(report.Recipients, finishReportRecipient(r, senders, peers))
	}
	return report, rows.Err()
}

func finishReportRecipient(r RecipientReport, senders, peers map[string]*ReportCount) RecipientReport {
	r.Answered.Name, r.Answered.Share = "replied", reportShare(r.Answered.Count, r.Total)
	r.NotAnswered = r.Total - r.Answered.Count
	rank := func(group map[string]*ReportCount) []ReportCount {
		ranked := make([]ReportCount, 0, len(group))
		for _, sender := range group {
			sender.Sessions = topReportCounts(sender.Sessions)
			slices.SortFunc(sender.Priorities, comparePriorities)
			if sender.Deliveries == nil {
				sender.Deliveries, sender.Alone = new(int), new(int)
			}
			ranked = append(ranked, *sender)
		}
		return topReportCounts(ranked)
	}
	r.Sections["senders"] = rank(senders)
	if len(peers) > 0 {
		r.Sections["between_sessions"] = rank(peers)
		r.Sections["between_sessions_to"] = topReportCounts(r.Sections["peer_to"])
	}
	delete(r.Sections, "peer_to")
	return r
}

type ReportFraction float64

func (f ReportFraction) MarshalJSON() ([]byte, error) {
	return strconv.AppendFloat(nil, float64(f), 'f', 4, 64), nil
}

func reportShare(count, total int) *ReportFraction {
	var share ReportFraction
	if total > 0 {
		share = ReportFraction(count) / ReportFraction(total)
	}
	return &share
}

func topReportCounts(counts []ReportCount) []ReportCount {
	order := func(a, b ReportCount) int { return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Name, b.Name)) }
	slices.SortFunc(counts, order)
	if len(counts) <= 12 {
		return counts
	}
	others := ReportCount{Name: "others"}
	for _, count := range counts[12:] {
		others.Count += count.Count
		// Deliveries can't be summed: senders share them.
		for _, p := range count.Priorities {
			if i := slices.IndexFunc(others.Priorities, func(o ReportCount) bool { return o.Name == p.Name }); i >= 0 {
				others.Priorities[i].Count += p.Count
			} else {
				others.Priorities = append(others.Priorities, ReportCount{Name: p.Name, Count: p.Count})
			}
		}
	}
	slices.SortFunc(others.Priorities, comparePriorities)
	counts = append(counts[:12], others)
	slices.SortStableFunc(counts, order)
	return counts
}

var priorityOrder = []string{"p0", "p1", "p3", "unranked"}

func comparePriorities(a, b ReportCount) int {
	return cmp.Compare(slices.Index(priorityOrder, a.Name), slices.Index(priorityOrder, b.Name))
}
