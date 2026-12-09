alter table den_projects.projects
    add column handle text;

comment on column den_projects.projects.handle is
  'Optional mutable alias shown and accepted in place of id at the edges (MCP, den-tool, den-web). Null means the handle is the id. Dependent services never store it; they store id.';

create unique index idx_den_projects_handle on den_projects.projects(handle) where handle is not null;

create or replace view den_projects.visible_projects as
select id, name, kind, visibility, owner, root_path, description, settings_json, created_at, updated_at, repository_url, crew_notify_json, handle
from den_projects.projects
where kind = 'project'
  and visibility = 'normal';

create or replace view den_projects.visible_spaces as
select id, name, kind, visibility, owner, root_path, description, settings_json, created_at, updated_at, repository_url, crew_notify_json, handle
from den_projects.projects
where visibility not in ('hidden', 'archived');
