package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/AindriuB/rig-hq/internal/address"
	"github.com/jackc/pgx/v5"
)

// Typed publish errors (spec section 3). ErrNotMember covers both "not a
// member" and "no such team" so callers cannot tell them apart.
var (
	ErrNotMember        = errors.New("postgres: not a member of the addressed team")
	ErrUnknownTopic     = errors.New("postgres: unknown topic")
	ErrAudienceRequired = errors.New("postgres: audience required")
)

// noticeLockKey is the pg_advisory_xact_lock key that serialises publishers,
// so pos order equals commit order.
const noticeLockKey int64 = 0x726967626e // "rigbn"

// NoticeInput is a notice to publish.
type NoticeInput struct {
	Sender, TokenID, Title, Body                                string
	SubjectRepo, SubjectDependency, SubjectVersion, SubjectTask string
	To                                                          []string
}

// Notice is a stored notice. To lists the addresses visible to the caller (team
// addresses trimmed to their teams), Via the subset of To in their address set;
// AckedAt is the caller's own acknowledgement time.
type Notice struct {
	ID, Sender, Title, Body                                     string
	Pos                                                         int64
	SubjectRepo, SubjectDependency, SubjectVersion, SubjectTask string
	To, Via                                                     []string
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

// PublishNotice stores a notice and its addresses in one transaction. Under the
// publisher lock it checks the sender's membership, picks the default
// destination when In.To is empty, and requires every topic to be live.
func (s *Store) PublishNotice(ctx context.Context, realm int64, in NoticeInput) (Notice, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Notice{}, fmt.Errorf("publish notice: %w", err)
	}
	n := Notice{
		ID: hex.EncodeToString(raw[:]), Sender: in.Sender, Title: in.Title, Body: in.Body,
		SubjectRepo: in.SubjectRepo, SubjectDependency: in.SubjectDependency,
		SubjectVersion: in.SubjectVersion, SubjectTask: in.SubjectTask,
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Notice{}, fmt.Errorf("publish notice: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := s.publishNoticeTx(ctx, tx, realm, in, &n); err != nil {
		if errors.Is(err, ErrNotMember) || errors.Is(err, ErrUnknownTopic) || errors.Is(err, ErrAudienceRequired) {
			return Notice{}, err
		}
		return Notice{}, fmt.Errorf("publish notice: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Notice{}, fmt.Errorf("publish notice: %w", err)
	}
	return n, nil
}

func queryStrings(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]string, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// publishNoticeTx runs the locked steps of PublishNotice.
func (s *Store) publishNoticeTx(ctx context.Context, tx pgx.Tx, realm int64, in NoticeInput, n *Notice) error {
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock($1)`, noticeLockKey); err != nil {
		return err
	}
	mine, err := queryStrings(ctx, tx, `select team from team_members where realm_id=$1 and subject=$2 order by team`, realm, in.Sender)
	if err != nil {
		return err
	}
	to := dedupSorted(in.To)
	if len(to) == 0 {
		if len(mine) == 0 {
			return ErrNotMember
		}
		pick := mine
		if in.SubjectRepo != "" {
			cand, err := queryStrings(ctx, tx, `select team from team_repos
				where realm_id=$1 and repo_key=$2 and team = any($3) order by team`, realm, in.SubjectRepo, mine)
			if err != nil {
				return err
			}
			if len(cand) > 0 {
				pick = cand
			}
		}
		if len(pick) != 1 {
			return ErrAudienceRequired
		}
		to = []string{address.Team(pick[0])}
	} else {
		var topics []string
		for _, a := range to {
			kind, name, err := address.Parse(a)
			if err != nil {
				return err
			}
			switch kind {
			case address.KindTeam:
				if !slices.Contains(mine, name) {
					return ErrNotMember
				}
			case address.KindTopic:
				topics = append(topics, name)
			}
		}
		if len(topics) > 0 {
			live, err := queryStrings(ctx, tx, `select name from topics
				where realm_id=$1 and name = any($2) and deleted_at is null for share`, realm, topics)
			if err != nil {
				return err
			}
			if len(live) != len(topics) {
				return ErrUnknownTopic
			}
		}
	}
	n.To = to
	if err := tx.QueryRow(ctx, `insert into notices
		(realm_id, id, sender, token_id, title, body, subject_repo, subject_dependency, subject_version, subject_task)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) returning pos, created_at`,
		realm, n.ID, in.Sender, nullStr(in.TokenID), in.Title, in.Body,
		nullStr(in.SubjectRepo), nullStr(in.SubjectDependency), nullStr(in.SubjectVersion), nullStr(in.SubjectTask),
	).Scan(&n.Pos, &n.CreatedAt); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into notice_addresses (realm_id, notice_id, address)
		select $1, $2, unnest($3::text[])`, realm, n.ID, to)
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

// AddressSet returns the sorted address set of subject: team/<t> for each of
// teams, plus topic/<x> for each live topic subject or one of teams subscribes.
func (s *Store) AddressSet(ctx context.Context, realm int64, subject string, teams []string) ([]string, error) {
	if teams == nil {
		teams = []string{}
	}
	rows, err := s.pool.Query(ctx, `
select 'topic/' || p.name from topics p
where p.realm_id=$1 and p.deleted_at is null and (
  exists (select 1 from topic_subscriptions s where s.realm_id=p.realm_id and s.topic=p.name and s.subject=$2)
  or exists (select 1 from team_topics t where t.realm_id=p.realm_id and t.topic=p.name and t.team = any($3)))`,
		realm, subject, teams)
	if err != nil {
		return nil, fmt.Errorf("address set: %w", err)
	}
	defer rows.Close()
	out := teamAddrs(teams)
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, fmt.Errorf("address set: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("address set: %w", err)
	}
	sort.Strings(out)
	return out, nil
}

func teamAddrs(teams []string) []string {
	out := make([]string, 0, len(teams))
	for _, t := range teams {
		out = append(out, address.Team(t))
	}
	return out
}

// TopicLive reports whether name is a topic that has not been retired.
func (s *Store) TopicLive(ctx context.Context, realm int64, name string) (bool, error) {
	var ok bool
	if err := s.pool.QueryRow(ctx, `select exists (select 1 from topics
		where realm_id=$1 and name=$2 and deleted_at is null)`, realm, name).Scan(&ok); err != nil {
		return false, fmt.Errorf("topic live: %w", err)
	}
	return ok, nil
}

// TeamAddressKnown reports whether team has a teams row or any notice sent to
// team/<team>.
func (s *Store) TeamAddressKnown(ctx context.Context, realm int64, team string) (bool, error) {
	var ok bool
	if err := s.pool.QueryRow(ctx, `select exists (select 1 from teams where realm_id=$1 and name=$2)
		or exists (select 1 from notice_addresses where realm_id=$1 and address=$3)`,
		realm, team, address.Team(team)).Scan(&ok); err != nil {
		return false, fmt.Errorf("team address known: %w", err)
	}
	return ok, nil
}

// ListNotices returns notices with pos > since, in pos order, at most limit.
// all selects every notice; otherwise a notice needs an address in addrs. To
// is trimmed to teams' addresses plus every topic address (untrimmed when all);
// Via is To's subset in addrs. AckedAt is subject's own acknowledgement.
func (s *Store) ListNotices(ctx context.Context, realm int64, all bool, addrs, teams []string, subject string, since int64, limit int) ([]Notice, error) {
	return s.listNotices(ctx, realm, all, addrs, addrs, all, teams, subject, since, limit)
}

// ListNoticesAt returns every notice sent to addr, with Via == [addr]. all and
// teams only trim To, as in ListNotices.
func (s *Store) ListNoticesAt(ctx context.Context, realm int64, addr string, all bool, teams []string, subject string, since int64, limit int) ([]Notice, error) {
	one := []string{addr}
	return s.listNotices(ctx, realm, false, one, one, all, teams, subject, since, limit)
}

func (s *Store) listNotices(ctx context.Context, realm int64, filterAll bool, filter, via []string, trimAll bool, teams []string, subject string, since int64, limit int) ([]Notice, error) {
	if filter == nil {
		filter = []string{}
	}
	if via == nil {
		via = []string{}
	}
	rows, err := s.pool.Query(ctx, `
select n.id, n.pos, n.sender, n.title, n.body,
       n.subject_repo, n.subject_dependency, n.subject_version, n.subject_task, n.created_at,
       (select coalesce(array_agg(a.address), '{}') from notice_addresses a
         where a.realm_id=n.realm_id and a.notice_id=n.id
           and ($2 or a.address like 'topic/%' or a.address = any($4))),
       (select coalesce(array_agg(a.address), '{}') from notice_addresses a
         where a.realm_id=n.realm_id and a.notice_id=n.id and a.address = any($5)
           and ($2 or a.address like 'topic/%' or a.address = any($4))),
       (select k.acked_at from notice_acks k
         where k.realm_id=n.realm_id and k.notice_id=n.id and k.subject=$6)
from notices n
where n.realm_id=$1 and n.pos > $7
  and ($3 or exists (select 1 from notice_addresses a
        where a.realm_id=n.realm_id and a.notice_id=n.id and a.address = any($8)))
order by n.pos
limit $9`, realm, trimAll, filterAll, teamAddrs(teams), via, subject, since, filter, limit)
	if err != nil {
		return nil, fmt.Errorf("list notices: %w", err)
	}
	defer rows.Close()
	var out []Notice
	for rows.Next() {
		var n Notice
		var repo, dep, ver, task *string
		if err := rows.Scan(&n.ID, &n.Pos, &n.Sender, &n.Title, &n.Body, &repo, &dep, &ver, &task,
			&n.CreatedAt, &n.To, &n.Via, &n.AckedAt); err != nil {
			return nil, fmt.Errorf("list notices: %w", err)
		}
		sort.Strings(n.To)
		sort.Strings(n.Via)
		n.SubjectRepo, n.SubjectDependency, n.SubjectVersion, n.SubjectTask = deref(repo), deref(dep), deref(ver), deref(task)
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list notices: %w", err)
	}
	return out, nil
}

// AckNotice records subject's acknowledgement. A notice that is absent, or that
// the caller cannot see, is ErrNotFound. Visible means: all, a team address in
// addrs, or any topic address (live or retired). created is false when the
// acknowledgement already existed; the stored one is returned.
func (s *Store) AckNotice(ctx context.Context, realm int64, id string, all bool, addrs []string, in AckInput) (Ack, bool, error) {
	if addrs == nil {
		addrs = []string{}
	}
	var visible bool
	err := s.pool.QueryRow(ctx, `select exists (select 1 from notices n where n.realm_id=$1 and n.id=$2
		and ($3 or exists (select 1 from notice_addresses a
			where a.realm_id=n.realm_id and a.notice_id=n.id
			  and (a.address like 'topic/%' or a.address = any($4)))))`,
		realm, id, all, addrs).Scan(&visible)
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
