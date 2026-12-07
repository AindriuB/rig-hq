package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrUnknownTeam is returned by PublishNotice when an audience team is not
// defined. The error text names the missing teams.
var ErrUnknownTeam = errors.New("postgres: unknown team")

// noticeLockKey is the pg_advisory_xact_lock key that serialises publishers,
// so pos order equals commit order.
const noticeLockKey int64 = 0x726967626e // "rigbn"

// NoticeInput is a notice to publish.
type NoticeInput struct {
	Sender, TokenID, Title, Body                                string
	SubjectRepo, SubjectDependency, SubjectVersion, SubjectTask string
	Audience                                                    []string
}

// Notice is a stored notice. Audience lists only the teams in the caller's
// scope; AckedAt is the caller's own acknowledgement time.
type Notice struct {
	ID, Sender, Title, Body                                     string
	Pos                                                         int64
	SubjectRepo, SubjectDependency, SubjectVersion, SubjectTask string
	Audience                                                    []string
	CreatedAt                                                   time.Time
	AckedAt                                                     *time.Time
}

// AckInput identifies who acknowledges a notice.
type AckInput struct{ Subject, TokenID, Task string }

// Ack is a stored acknowledgement.
type Ack struct {
	NoticeID, Subject, TokenID, Task string
	AckedAt                          time.Time
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// PublishNotice stores a notice and its audience in one transaction that
// holds the publisher lock before pos is assigned.
func (s *Store) PublishNotice(ctx context.Context, realm int64, in NoticeInput) (Notice, error) {
	aud := dedupSorted(in.Audience)
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Notice{}, fmt.Errorf("publish notice: %w", err)
	}
	n := Notice{
		ID: hex.EncodeToString(raw[:]), Sender: in.Sender, Title: in.Title, Body: in.Body,
		SubjectRepo: in.SubjectRepo, SubjectDependency: in.SubjectDependency,
		SubjectVersion: in.SubjectVersion, SubjectTask: in.SubjectTask, Audience: aud,
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Notice{}, fmt.Errorf("publish notice: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := s.publishNoticeTx(ctx, tx, realm, in, aud, &n); err != nil {
		if errors.Is(err, ErrUnknownTeam) {
			return Notice{}, err
		}
		return Notice{}, fmt.Errorf("publish notice: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Notice{}, fmt.Errorf("publish notice: %w", err)
	}
	return n, nil
}

// publishNoticeTx runs the locked insert steps of PublishNotice.
func (s *Store) publishNoticeTx(ctx context.Context, tx pgx.Tx, realm int64, in NoticeInput, aud []string, n *Notice) error {
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock($1)`, noticeLockKey); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `select name from teams where realm_id=$1 and name = any($2)`, realm, aud)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var missing []string
	for _, t := range aud {
		if !have[t] {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s", ErrUnknownTeam, strings.Join(missing, ", "))
	}
	if err := tx.QueryRow(ctx, `insert into notices
		(realm_id, id, sender, token_id, title, body, subject_repo, subject_dependency, subject_version, subject_task)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) returning pos, created_at`,
		realm, n.ID, in.Sender, nullStr(in.TokenID), in.Title, in.Body,
		nullStr(in.SubjectRepo), nullStr(in.SubjectDependency), nullStr(in.SubjectVersion), nullStr(in.SubjectTask),
	).Scan(&n.Pos, &n.CreatedAt); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into notice_audience (realm_id, notice_id, team)
		select $1, $2, unnest($3::text[])`, realm, n.ID, aud)
	return err
}

func dedupSorted(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// ListNotices returns notices with pos > since whose audience includes one of
// teams, in pos order, at most limit. teams == nil is org-wide; an empty
// non-nil teams returns nothing. Audience is limited to teams (all teams when
// org-wide); AckedAt is subject's own acknowledgement.
func (s *Store) ListNotices(ctx context.Context, realm int64, teams []string, subject string, since int64, limit int) ([]Notice, error) {
	if teams != nil && len(teams) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
select n.id, n.pos, n.sender, n.title, n.body,
       n.subject_repo, n.subject_dependency, n.subject_version, n.subject_task, n.created_at,
       (select coalesce(array_agg(a.team order by a.team), '{}') from notice_audience a
         where a.realm_id=n.realm_id and a.notice_id=n.id and ($2::text[] is null or a.team = any($2))),
       (select k.acked_at from notice_acks k
         where k.realm_id=n.realm_id and k.notice_id=n.id and k.subject=$3)
from notices n
where n.realm_id=$1 and n.pos > $4
  and ($2::text[] is null or exists (select 1 from notice_audience a
        where a.realm_id=n.realm_id and a.notice_id=n.id and a.team = any($2)))
order by n.pos
limit $5`, realm, teams, subject, since, limit)
	if err != nil {
		return nil, fmt.Errorf("list notices: %w", err)
	}
	defer rows.Close()
	var out []Notice
	for rows.Next() {
		var n Notice
		var repo, dep, ver, task *string
		if err := rows.Scan(&n.ID, &n.Pos, &n.Sender, &n.Title, &n.Body, &repo, &dep, &ver, &task,
			&n.CreatedAt, &n.Audience, &n.AckedAt); err != nil {
			return nil, fmt.Errorf("list notices: %w", err)
		}
		n.SubjectRepo, n.SubjectDependency, n.SubjectVersion, n.SubjectTask = deref(repo), deref(dep), deref(ver), deref(task)
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list notices: %w", err)
	}
	return out, nil
}

// AckNotice records subject's acknowledgement. A notice that is absent or has
// no audience team in teams (nil is org-wide) is ErrNotFound. created is false
// when the acknowledgement already existed; the stored one is returned.
func (s *Store) AckNotice(ctx context.Context, realm int64, id string, teams []string, in AckInput) (Ack, bool, error) {
	var visible bool
	err := s.pool.QueryRow(ctx, `select exists (select 1 from notices n where n.realm_id=$1 and n.id=$2
		and ($3::text[] is null or exists (select 1 from notice_audience a
			where a.realm_id=n.realm_id and a.notice_id=n.id and a.team = any($3))))`,
		realm, id, teams).Scan(&visible)
	if err != nil {
		return Ack{}, false, fmt.Errorf("ack notice: %w", err)
	}
	if !visible {
		return Ack{}, false, ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `insert into notice_acks (realm_id, notice_id, subject, token_id, task)
		values ($1,$2,$3,$4,$5) on conflict do nothing`,
		realm, id, in.Subject, nullStr(in.TokenID), nullStr(in.Task))
	if err != nil {
		return Ack{}, false, fmt.Errorf("ack notice: %w", err)
	}
	a := Ack{NoticeID: id}
	var tok, task *string
	if err := s.pool.QueryRow(ctx, `select subject, token_id, task, acked_at from notice_acks
		where realm_id=$1 and notice_id=$2 and subject=$3`, realm, id, in.Subject).
		Scan(&a.Subject, &tok, &task, &a.AckedAt); err != nil {
		return Ack{}, false, fmt.Errorf("ack notice: %w", err)
	}
	a.TokenID, a.Task = deref(tok), deref(task)
	return a, tag.RowsAffected() == 1, nil
}
