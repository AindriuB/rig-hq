-- Notice addresses (team/<t>, topic/<x>) replace notice_audience. Take the
-- publish lock first (key = noticeLockKey in notices.go, 0x726967626e), then
-- block writers to notice_audience while it is copied and dropped. No
-- old-version node may run against the database after this migration.
select pg_advisory_xact_lock(491394654830);
lock table notice_audience in share mode;

create table topics (
    realm_id   bigint not null references realms(id),
    name       text not null,
    created_at timestamptz not null default now(),
    deleted_at timestamptz null,
    primary key (realm_id, name)
);

create table topic_subscriptions (
    realm_id   bigint not null,
    topic      text not null,
    subject    text not null,
    created_at timestamptz not null default now(),
    primary key (realm_id, topic, subject),
    foreign key (realm_id, topic) references topics (realm_id, name) on delete cascade
);
create index topic_subscriptions_subject on topic_subscriptions (realm_id, subject);

create table team_topics (
    realm_id      bigint not null,
    team          text not null,
    topic         text not null,
    subscribed_by text not null,
    created_at    timestamptz not null default now(),
    primary key (realm_id, team, topic),
    foreign key (realm_id, team) references teams (realm_id, name) on delete cascade,
    foreign key (realm_id, topic) references topics (realm_id, name) on delete cascade
);

create table notice_addresses (
    realm_id  bigint not null,
    notice_id text not null,
    address   text not null,
    primary key (realm_id, notice_id, address),
    foreign key (realm_id, notice_id) references notices (realm_id, id)
);
create index notice_addresses_address on notice_addresses (realm_id, address, notice_id);

insert into notice_addresses (realm_id, notice_id, address)
select realm_id, notice_id, 'team/' || team from notice_audience;

drop table notice_audience;
