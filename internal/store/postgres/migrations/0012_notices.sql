-- Advisory notices between teams, separate from task events. No foreign key to
-- teams: deleting a team keeps the history.
create table notices (
    realm_id           bigint not null references realms(id),
    pos                bigint generated always as identity unique,
    id                 text not null,
    sender             text not null,
    token_id           text,
    title              text not null,
    body               text not null,
    subject_repo       text,
    subject_dependency text,
    subject_version    text,
    subject_task       text,
    created_at         timestamptz not null default now(),
    primary key (realm_id, id)
);
create index notices_realm_pos on notices (realm_id, pos);

create table notice_audience (
    realm_id  bigint not null,
    notice_id text not null,
    team      text not null,
    primary key (realm_id, notice_id, team),
    foreign key (realm_id, notice_id) references notices (realm_id, id)
);
create index notice_audience_team on notice_audience (realm_id, team, notice_id);

create table notice_acks (
    realm_id  bigint not null,
    notice_id text not null,
    subject   text not null,
    token_id  text,
    task      text,
    acked_at  timestamptz not null default now(),
    primary key (realm_id, notice_id, subject),
    foreign key (realm_id, notice_id) references notices (realm_id, id)
);
