create table teams (
    realm_id   bigint not null references realms(id),
    name       text not null,
    created_at timestamptz not null default now(),
    primary key (realm_id, name)
);

create table team_members (
    realm_id bigint not null references realms(id),
    team     text not null,
    subject  text not null,
    primary key (realm_id, team, subject),
    foreign key (realm_id, team) references teams (realm_id, name) on delete cascade
);

create table team_repos (
    realm_id bigint not null references realms(id),
    team     text not null,
    repo_key text not null,
    primary key (realm_id, team, repo_key),
    foreign key (realm_id, team) references teams (realm_id, name) on delete cascade
);

create index team_repos_repo_idx on team_repos (realm_id, repo_key);

create table developers (
    realm_id   bigint not null references realms(id),
    subject    text not null,
    first_seen timestamptz not null,
    last_seen  timestamptz not null,
    primary key (realm_id, subject)
);

create table repos (
    realm_id   bigint not null references realms(id),
    repo_key   text not null,
    first_seen timestamptz not null,
    last_seen  timestamptz not null,
    primary key (realm_id, repo_key)
);

create table sources (
    realm_id         bigint not null references realms(id),
    repo_key         text not null,
    clone_id         text not null,
    developer        text not null,
    workflow_name    text not null,
    workflow_version bigint not null,
    first_seen       timestamptz not null,
    last_seen        timestamptz not null,
    primary key (realm_id, repo_key, clone_id)
);
