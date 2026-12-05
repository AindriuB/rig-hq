create table workflow_definitions (
    realm_id         bigint      not null references realms(id),
    workflow_name    text        not null,
    workflow_version bigint      not null check (workflow_version >= 1),
    definition       jsonb       not null,
    updated_at       timestamptz not null,
    primary key (realm_id, workflow_name, workflow_version)
);
