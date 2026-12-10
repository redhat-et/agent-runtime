/* ==========================================================================
   Agent Runtime — visual POC
   Vanilla JS + stock PatternFly 6 markup. No build step, no framework.
   Concepts exercised (from the ideabot architecture review):
     - Agent lifecycle with idle offload and resume
     - OpenShell sandboxes: gateway health, policy catalog, quarantine
     - Agent catalog (AgentTemplate CRD) + a playground that calls the agent
     - Least-privilege agent policy positioned against OpenClaw Enterprise
   ========================================================================== */
(function () {
  'use strict';

  const ic = window.pfIcon;
  const $ = (sel, root) => (root || document).querySelector(sel);
  const esc = (v) => String(v).replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ));

  let PROJECT = 'ideabot';
  const REGION = 'us-east-1';

  /* ---------------------------------------------------------------- data --- */

  // The catalog is fetched from GET /api/v1/catalog. Each entry is an
  // AgentTemplate CRD: the image lives there, never in the create request.
  const CATALOG = [];

  // Sandbox policies are fetched from GET /api/v1/policies. They are the
  // selectable, deployer-owned OpenShell policy documents.
  const POLICIES = [];

  // The in-cluster OpenShell gateway, reported by GET /api/v1/openshell/gateway.
  const GATEWAY = {
    name: 'openshell', namespace: 'openshell', address: '', version: '', reachable: false, tls: false,
  };

  const MODELS = ['gpt-4o-mini', 'llama-3.3-70b', 'granite-3.1-8b'];
  const ZONES = ['us-east-1a', 'us-east-1b', 'us-east-1c'];

  const PHASES = {
    scheduled: { key: 'scheduled', label: 'Scheduled', icon: 'check-circle', tone: 'ok' },
    offloaded: { key: 'offloaded', label: 'Offloaded (idle)', icon: 'asleep', tone: 'info' },
    starting: { key: 'starting', label: 'Sandbox starting', icon: 'in-progress', tone: 'info' },
    building: { key: 'building', label: 'Building image', icon: 'in-progress', tone: 'info' },
    provisioning: { key: 'provisioning', label: 'Provisioning', icon: 'in-progress', tone: 'info' },
    quarantined: { key: 'quarantined', label: 'Quarantined', icon: 'warning-triangle', tone: 'warning' },
  };

  // Empty until an agent is created through the API. There is no seed data:
  // every row here is the result of a real Agent resource in the cluster.
  const AGENTS = [];

  const agentNameFor = (role) => {
    const match = AGENTS.find((a) => a.name.indexOf('-' + role + '-') !== -1);
    return match ? match.name : '';
  };

  // Live event log; starts empty and is filled from the API.
  const ACTIVITY = [];

  const ACTIVITY_ICONS = { agent: 'robot', policy: 'shield-alt', playground: 'terminal', skill: 'code' };
  const ACTIVITY_TONES = { agent: 'ok', policy: 'warning', playground: 'warning', skill: 'info' };
  const ACTIVITY_LABELS = { agent: 'Agent', policy: 'Policy', playground: 'Playground', skill: 'Catalog' };

  function nowClock() {
    const d = new Date();
    return String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0');
  }

  function logActivity(kind, text, action, target, tone) {
    ACTIVITY.unshift({
      kind: kind,
      icon: ACTIVITY_ICONS[kind] || 'info-alt',
      tone: tone || ACTIVITY_TONES[kind] || 'info',
      text: text,
      action: action || null,
      target: target || null,
      when: 'just now',
      time: nowClock(),
    });
    if (ACTIVITY.length > 80) ACTIVITY.length = 80;
  }

  const NAV = [
    {
      title: 'Agent platform', icon: 'package',
      items: [
        { label: 'Home', expanded: true, sub: [
          { label: 'Overview', view: 'overview' },
          { label: 'Activity feed', view: 'activity' },
        ] },
        { label: 'Favorites', sub: ['Pinned agents'] },
        {
          label: 'Agents', expanded: true,
          sub: [
            { label: 'All agents', tab: 'agents' },
            { label: 'Idle & offloaded', tab: 'agents', phase: 'offloaded' },
            { label: 'Quarantined', tab: 'agents', phase: 'quarantined' },
          ],
        },
        {
          label: 'Catalog', sub: [
            { label: 'Agent catalog', tab: 'catalog' },
            { label: 'Playground', tab: 'playground' },
          ],
        },
        {
          label: 'OpenShell', sub: [
            { label: 'Sandboxes', tab: 'openshell', os: 'sandboxes' },
            { label: 'Policies', tab: 'openshell', os: 'policy' },
            { label: 'Quarantine', tab: 'openshell', os: 'quarantine' },
          ],
        },
      ],
    },
  ];

  /* --------------------------------------------------------------- state --- */

  const state = {
    tab: 'agents',
    favorite: false,
    navOpen: {},
    agents: { sortBy: 'name', sortDir: 'asc', filter: '', phase: 'all', page: 1, pageSize: 19 },
    selected: null,
    catalogFilter: '',
    playground: newPlayground(),
    wizard: null,
    os: { selected: null, tab: 'sandboxes', policyTarget: null },
    apiError: null,
    live: false,
    busy: false,
    session: { user: '', namespace: PROJECT, ownNamespace: PROJECT, namespaces: [PROJECT], org: '', owner: false, authDisabled: true, signOutPath: '/oauth2/sign_out' },
    access: { namespace: PROJECT, owner: '', users: [] },
    activeNamespace: '',
  };

  NAV.forEach((section) => section.items.forEach((item, idx) => {
    if (item.expanded) state.navOpen[section.title + ':' + idx] = true;
  }));

  /* ----------------------------------------------------------- live API --- */

  // The console renders whatever the API returns; there is no local seed data.
  // /api is served same-origin by nginx, which proxies to the agent-runtime API.
  const API = {
    base: '/api/v1',
    async request(path, options) {
      const { skipNamespace, headers: callerHeaders, ...rest } = options || {};
      const headers = {
        ...(callerHeaders || {}),
        'Content-Type': 'application/json',
      };
      if (state.activeNamespace && !skipNamespace) headers['X-Agent-Namespace'] = state.activeNamespace;
      const res = await fetch(API.base + path, {
        ...rest,
        headers: headers,
      });
      if (!res.ok) {
        let message = res.status + ' ' + res.statusText;
        try {
          const body = await res.json();
          if (body && body.error) message = body.error;
        } catch (e) { /* non-JSON error body */ }
        throw new Error(message);
      }
      if (res.status === 204) return null;
      const type = res.headers.get('content-type') || '';
      return type.indexOf('application/json') !== -1 ? res.json() : res.text();
    },
    listAgents() { return API.request('/agents'); },
    catalog() { return API.request('/catalog'); },
    policies() { return API.request('/policies'); },
    gateway() { return API.request('/openshell/gateway'); },
    createAgent(body) { return API.request('/agents', { method: 'POST', body: JSON.stringify(body) }); },
    deleteAgent(name) { return API.request('/agents/' + encodeURIComponent(name), { method: 'DELETE' }); },
    action(name, verb) { return API.request('/agents/' + encodeURIComponent(name) + '/' + verb, { method: 'POST' }); },
    quarantine(name, reason, detail) {
      return API.request('/agents/' + encodeURIComponent(name) + '/quarantine', {
        method: 'POST', body: JSON.stringify({ reason: reason, detail: detail }),
      });
    },
    release(name) { return API.request('/agents/' + encodeURIComponent(name) + '/release', { method: 'POST' }); },
    chat(name, prompt) {
      return API.request('/agents/' + encodeURIComponent(name) + '/chat', {
        method: 'POST', body: JSON.stringify({ prompt: prompt }),
      });
    },
    activity() { return API.request('/activity'); },
    me(withoutNamespace) { return API.request('/me', withoutNamespace ? { skipNamespace: true } : undefined); },
    access() { return API.request('/access'); },
    grantAccess(username) {
      return API.request('/access', { method: 'POST', body: JSON.stringify({ username: username }) });
    },
    revokeAccess(username) {
      return API.request('/access/' + encodeURIComponent(username), { method: 'DELETE' });
    },
  };

  const PHASE_BY_API = {
    Running: PHASES.scheduled,
    Starting: PHASES.starting,
    Pending: PHASES.starting,
    Building: PHASES.building,
    Provisioning: PHASES.provisioning,
    Offloaded: PHASES.offloaded,
    Quarantined: PHASES.quarantined,
    Error: PHASES.quarantined,
  };

  function agentFromApi(v) {
    return {
      name: v.name,
      namespace: v.namespace,
      sandbox: v.sandbox,
      isolation: v.isolation,
      egress: v.egress,
      ttl: v.ttl,
      phase: PHASE_BY_API[v.phase] || PHASES.starting,
      runtime: v.runtime,
      template: v.template || '',
      templateName: v.templateName || v.template || '',
      policy: v.policy || '',
      policyName: v.policyName || v.policy || '',
      policyRevision: v.policyRevision || 0,
      quarantineReason: v.quarantineReason || '',
      quarantineDetail: v.quarantineDetail || '',
      quarantinedAt: v.quarantinedAt || '',
      description: v.description || '',
      examples: v.examples || [],
      model: v.model,
      image: v.image || '',
      lastActive: v.lastActive,
      idlePolicy: v.idlePolicy,
      service: v.service,
      replicas: v.availableReplicas,
      message: v.message,
      build: v.build || null,
    };
  }

  function activityFromApi(e) {
    const icon = e.kind === 'policy' ? 'shield-alt'
      : e.reason === 'Hibernated' ? 'asleep'
        : e.reason === 'Resumed' ? 'play'
          : e.reason === 'Created' ? 'check-circle'
            : e.reason === 'ReconcileFailed' ? 'warning-triangle' : 'info-alt';
    return {
      kind: e.kind,
      icon: icon,
      tone: e.type === 'Warning' ? 'warning' : (e.reason === 'Hibernated' ? 'info' : 'ok'),
      text: e.text,
      action: e.agent ? 'agent-open' : null,
      target: e.agent || null,
      when: e.when,
      time: e.time,
    };
  }

  // refreshSession re-reads the grant list without sending the active
  // namespace, so a revoked grant is noticed and the console falls back to the
  // user's own namespace instead of staying on a stale project.
  let lastSessionAt = 0;
  let liveRequest = 0;

  async function refreshSession() {
    const active = state.activeNamespace;
    const me = await API.me(true);
    const namespaces = (me && me.namespaces && me.namespaces.length)
      ? me.namespaces : [((me && me.namespace) || PROJECT)];
    if (active && namespaces.indexOf(active) !== -1) {
      me.namespace = active;
    } else if (active) {
      state.activeNamespace = (me && me.namespace) || '';
    }
    state.session = Object.assign(state.session, me || {});
    if (!state.activeNamespace && state.session.namespace) {
      state.activeNamespace = state.session.namespace;
    }
    if (state.session.namespace) PROJECT = state.session.namespace;
    return me;
  }

  // refreshLive pulls authoritative state from the API and re-renders. Quiet
  // refreshes skip the table so a focused filter or an open wizard is not
  // clobbered by the poll.
  async function refreshLive(options) {
    const quiet = options && options.quiet;
    const requestID = ++liveRequest;
    const requestNamespace = state.activeNamespace;
    if (!quiet || Date.now() - lastSessionAt > 15000) {
      try {
        await refreshSession();
      } catch (err) {
        // The full refresh below reports the API error banner.
      }
      lastSessionAt = Date.now();
    }
    try {
      const [agents, activity, catalog, policies, gateway, access] = await Promise.all([
      API.listAgents(), API.activity(), API.catalog(), API.policies(), API.gateway(), API.access(),
    ]);
      if (requestID !== liveRequest || requestNamespace !== state.activeNamespace) return;
      AGENTS.splice(0, AGENTS.length, ...agents.map(agentFromApi));
      ACTIVITY.splice(0, ACTIVITY.length, ...activity.map(activityFromApi));
      CATALOG.splice(0, CATALOG.length, ...catalog);
      POLICIES.splice(0, POLICIES.length, ...policies);
      Object.assign(GATEWAY, gateway || {});
      Object.assign(state.access, access || {});
      state.apiError = null;
      state.live = true;
    } catch (err) {
      state.apiError = String(err && err.message ? err.message : err);
      state.live = false;
    }

    if (quiet) {
      if (state.wizard) return;
      const focused = document.activeElement;
      const typing = focused && (focused.tagName === 'INPUT' || focused.tagName === 'TEXTAREA');
      renderNav();
      renderChrome();
      if (!typing) renderTabBody();
      return;
    }
    renderAll();
  }

  function apiBanner() {
    if (!state.apiError) return '';
    return '<div class="pf-v6-c-alert pf-m-danger pf-m-inline console-mb-md" role="alert">' +
      '<div class="pf-v6-c-alert__icon">' + ic('warning-triangle') + '</div>' +
      '<p class="pf-v6-c-alert__title"><span class="pf-v6-screen-reader">Danger alert:</span>' +
      'Cannot reach the agent runtime API</p>' +
      '<div class="pf-v6-c-alert__description">' + esc(state.apiError) +
      '. The console shows no local data; start the API or check the /api proxy.' +
      '<button class="pf-v6-c-button pf-m-link pf-m-inline" type="button" data-action="api-retry">Retry</button>' +
      '</div></div>';
  }

  /* ------------------------------------------------------------- helpers --- */

  const activeAgents = () => AGENTS.slice();

  function agentByName(name) {
    return AGENTS.find((a) => a.name === name) || null;
  }

  function catalogByName(name) {
    return CATALOG.find((c) => c.name === name) || null;
  }

  function policyByName(name) {
    return POLICIES.find((p) => p.name === name) || null;
  }

  function quarantinedAgents() {
    return AGENTS.filter((a) => a.phase.key === 'quarantined');
  }

  function agentPolicyName(agent) {
    if (agent.policyName) return agent.policyName;
    if (agent.policy) return agent.policy;
    return '—';
  }

  function policyEgress(name) {
    const policy = policyByName(name);
    return policy && policy.egress ? policy.egress : 'deny-all';
  }

  function filteredAgents() {
    const q = state.agents.filter.trim().toLowerCase();
    const phase = state.agents.phase;
    let rows = activeAgents();
    if (q) {
      rows = rows.filter((a) => (a.name + ' ' + a.sandbox).toLowerCase().includes(q));
    }
    if (phase !== 'all') rows = rows.filter((a) => a.phase.key === phase);
    const dir = state.agents.sortDir === 'asc' ? 1 : -1;
    const key = state.agents.sortBy;
    rows.sort((a, b) => {
      const av = key === 'phase' ? a.phase.label : a[key];
      const bv = key === 'phase' ? b.phase.label : b[key];
      return String(av).localeCompare(String(bv)) * dir;
    });
    return rows;
  }

  function labelHtml(text, color, outline) {
    return '<span class="pf-v6-c-label pf-m-compact ' + (outline ? 'pf-m-outline ' : '') + (color ? 'pf-m-' + color + ' ' : '') + '">' +
      '<span class="pf-v6-c-label__content"><span class="pf-v6-c-label__text">' + esc(text) + '</span></span></span>';
  }

  function agentEgress(agent) {
    return agent.egress || (agent.sandbox === 'Tidepool' ? 'deny-all' : 'allowlist');
  }

  function agentIsolation(agent) {
    return agent.isolation || (agent.sandbox === 'Tidepool' ? 'microVM' : 'gVisor');
  }

  function egressLabel(egress) {
    const color = egress === 'deny-all' ? 'orange' : egress === 'proxy' ? 'purple' : 'blue';
    return labelHtml(egress, color, true);
  }

  function avatar(letter, kind) {
    return '<span class="avatar avatar--' + kind + '" aria-hidden="true">' + esc(letter) + '</span>';
  }

  function phaseCell(phase) {
    return '<span class="cell-with-icon phase--' + phase.tone + '">' + ic(phase.icon) +
      '<span>' + esc(phase.label) + '</span></span>';
  }


  function menuItem(label, action, value, opts) {
    const o = opts || {};
    return '<li class="pf-v6-c-menu__list-item' + (o.disabled ? ' pf-m-disabled' : '') + '">' +
      '<button class="pf-v6-c-menu__item" type="button" data-action="' + action + '" data-value="' + esc(value == null ? '' : value) + '"' +
      (o.disabled ? ' disabled' : '') + '>' +
      '<span class="pf-v6-c-menu__item-main">' +
      (o.icon ? '<span class="pf-v6-c-menu__item-icon">' + ic(o.icon) + '</span>' : '') +
      '<span class="pf-v6-c-menu__item-text">' + label + '</span>' +
      (o.checked ? '<span class="pf-v6-c-menu__item-action"><span class="menu-check">' + ic('check') + '</span></span>' : '') +
      '</span></button></li>';
  }

  /* ---------------------------------------------------------------- icons --- */

  $('#brand-mark').innerHTML = ic('red-hat');

  /* ----------------------------------------------------------- masthead ---- */

  function renderMasthead() {
    const item = (inner) => '<div class="pf-v6-c-toolbar__item">' + inner + '</div>';
    $('#masthead-utils').innerHTML = [
      item('<button class="pf-v6-c-menu-toggle pf-m-plain" type="button" aria-label="Application launcher">' +
        '<span class="pf-v6-c-menu-toggle__icon">' + ic('th') + '</span></button>'),
      item('<button class="pf-v6-c-menu-toggle pf-m-plain" type="button" aria-label="Notifications">' +
        '<span class="pf-v6-c-menu-toggle__icon console-user__bell">' + ic('bell') +
        '<span class="pf-v6-c-badge pf-m-read">10</span></span></button>'),
      item('<button class="pf-v6-c-menu-toggle pf-m-plain" type="button" aria-label="Create">' +
        '<span class="pf-v6-c-menu-toggle__icon">' + ic('plus') + '</span></button>'),
      item('<button class="pf-v6-c-menu-toggle pf-m-plain" type="button" aria-label="Help">' +
        '<span class="pf-v6-c-menu-toggle__icon">' + ic('question-circle') + '</span></button>'),
      item(state.session.authDisabled
        ? '<span class="pf-v6-c-menu-toggle pf-m-text pf-m-plain console-user-static">' +
          '<span class="pf-v6-c-menu-toggle__text console-user">' + esc(state.session.user || 'local') + '</span></span>'
        : '<button class="pf-v6-c-menu-toggle pf-m-text pf-m-plain" type="button" data-action="sign-out" title="' +
          esc('Signed in as ' + (state.session.user || '') + ' — sign out') + '">' +
          '<span class="pf-v6-c-menu-toggle__text console-user">' + esc(state.session.user || 'Sign in') + ic('caret-down') + '</span></button>'),
    ].join('');
  }

  /* ----------------------------------------------------------------- nav --- */

  function navSubCurrent(sub) {
    if (sub.view) return state.tab === sub.view;
    if (!sub.tab) return false;
    if (sub.tab === 'agents') {
      if (state.tab !== 'agents') return false;
      return (sub.phase || 'all') === state.agents.phase;
    }
    if (sub.tab === 'catalog') return state.tab === 'catalog';
    if (sub.tab === 'playground') return state.tab === 'playground';
    if (sub.tab === 'openshell') {
      if (state.tab !== 'openshell') return false;
      if (sub.os === 'policy') return state.os.tab === 'policy';
      if (sub.os === 'quarantine') return state.os.tab === 'quarantine';
      return state.os.tab !== 'policy' && state.os.tab !== 'quarantine';
    }
    return false;
  }

  function revealNavSection(tab) {
    NAV.forEach((section) => section.items.forEach((item, idx) => {
      if (item.sub && item.sub.some((s) => typeof s !== 'string' && (s.tab === tab || s.view === tab))) {
        state.navOpen[section.title + ':' + idx] = true;
      }
    }));
  }

  function renderNav() {
    $('#nav').innerHTML = NAV.map((section) => {
      const items = section.items.map((item, idx) => {
        const key = section.title + ':' + idx;
        const open = !!state.navOpen[key];
        const hasSub = item.sub && item.sub.length;
        const link = hasSub
          ? '<button class="pf-v6-c-nav__link' + (item.current ? ' pf-m-current' : '') + '" type="button" data-action="nav-toggle" data-key="' + esc(key) + '" aria-expanded="' + open + '">' +
            '<span class="pf-v6-c-nav__link-text">' + esc(item.label) + '</span>' +
            '<span class="console-nav-chevron">' + ic(open ? 'caret-down' : 'caret-right') + '</span></button>'
          : '<a class="pf-v6-c-nav__link' + (item.current ? ' pf-m-current' : '') + '" href="#">' +
            '<span class="pf-v6-c-nav__link-text">' + esc(item.label) + '</span></a>';
        const sub = hasSub
          ? '<section class="pf-v6-c-nav__subnav"' + (open ? '' : ' hidden') + '><ul class="pf-v6-c-nav__list">' +
            item.sub.map((s) => {
              const label = typeof s === 'string' ? s : s.label;
              const tab = typeof s === 'string' ? '' : (s.tab || s.view || '');
              const phase = typeof s === 'string' ? '' : s.phase;
              const osView = typeof s === 'string' ? '' : (s.os || '');
              const current = typeof s === 'string' ? false : navSubCurrent(s);
              const badge = typeof s !== 'string' && s.os === 'quarantine' && osQuarantined().length
                ? '<span class="pf-v6-c-badge pf-m-read console-nav-badge">' + osQuarantined().length + '</span>' : '';
              return '<li class="pf-v6-c-nav__item"><a class="pf-v6-c-nav__link' + (current ? ' pf-m-current' : '') + '" href="#" data-action="nav-link"' +
                (tab ? ' data-tab="' + tab + '"' : '') + (phase ? ' data-phase="' + phase + '"' : '') +
                (osView ? ' data-os="' + osView + '"' : '') +
                (current ? ' aria-current="page"' : '') + '>' +
                '<span class="pf-v6-c-nav__link-text">' + esc(label) + badge + '</span></a></li>';
            }).join('') + '</ul></section>'
          : '';
        return '<li class="pf-v6-c-nav__item' + (hasSub ? ' pf-m-expandable' : '') + (open ? ' pf-m-expanded' : '') + '">' + link + sub + '</li>';
      }).join('');

      return '<section class="pf-v6-c-nav__section">' +
        '<h2 class="pf-v6-c-nav__section-title console-nav-section-title">' + ic(section.icon) +
        '<span>' + esc(section.title) + '</span></h2>' +
        '<ul class="pf-v6-c-nav__list">' + items + '</ul></section>';
    }).join('');
  }

  /* ------------------------------------------------------------- chrome ---- */

  function renderChrome() {
    $('#project-bar').innerHTML =
      '<button class="pf-v6-c-menu-toggle pf-m-text pf-m-plain console-project-toggle" type="button" data-action="project-menu">' +
      '<span class="pf-v6-c-menu-toggle__text"><span class="console-project-label">Project:</span>' +
      '<strong>' + esc(PROJECT) + '</strong></span>' +
      '<span class="pf-v6-c-menu-toggle__controls"><span class="pf-v6-c-menu-toggle__toggle-icon">' + ic('caret-down') + '</span></span>' +
      '</button>' +
      '<span class="muted" style="margin-inline-start:auto;font-size:.8125rem">' +
      ic('cluster') + ' ' + REGION + ' · ' + AGENTS.length + ' agents' +
      (state.live ? '<span class="console-live-dot" title="Live cluster state"></span>' : '') + '</span>';

    const pageTitle = {
      overview: 'Overview',
      activity: 'Activity feed',
      catalog: 'Catalog',
      playground: 'Playground',
      openshell: 'OpenShell',
    }[state.tab] || 'Agents';
    $('#page-head').innerHTML =
      '<h1 class="console-page-title">' + pageTitle + '</h1>' +
      '<div class="console-page-actions">' +
      '<button class="pf-v6-c-button pf-m-plain console-star' + (state.favorite ? ' pf-m-favorited' : '') + '" type="button" data-action="favorite" aria-label="Favorite agents">' +
      '<span class="pf-v6-c-button__icon">' + ic('star') + '</span></button>' +
      '<button class="pf-v6-c-button pf-m-primary console-create" type="button" data-action="open-wizard">' +
      '<span class="pf-v6-c-button__text">Create agent</span></button>' +
      '</div>';
  }

  /* --------------------------------------------------------------- tabs ---- */

  function renderTabBody() {
    const host = $('#tab-body');
    host.innerHTML = apiBanner() + '<div class="pf-v6-c-tab-content" role="tabpanel">' + renderTab(state.tab) + '</div>';
    if (state.tab === 'playground') scrollPgTranscript();
  }

  function renderTab(tab) {
    switch (tab) {
      case 'overview': return renderOverview();
      case 'activity': return renderActivity();
      case 'catalog': return renderCatalog();
      case 'playground': return renderPlayground();
      case 'openshell': return renderOpenShell();
      default: return renderAgents();
    }
  }

  /* ---------------------------------------------------- overview/activity --- */

  function activityItem(e, compact) {
    let attrs = '';
    if (e.action === 'tab') {
      attrs = ' data-action="tab" data-tab="' + esc(e.tab) + '"';
    } else if (e.action) {
      attrs = ' data-action="' + esc(e.action) + '" data-name="' + esc(e.target) + '"';
    }
    const text = e.action
      ? '<button class="activity-text activity-text--link" type="button"' + attrs + '>' + esc(e.text) + '</button>'
      : '<div class="activity-text">' + esc(e.text) + '</div>';
    return '<div class="activity-item' + (compact ? ' activity-item--compact' : '') + '">' +
      '<span class="activity-icon activity-icon--' + esc(e.tone || 'info') + '">' + ic(e.icon) + '</span>' +
      '<div class="activity-main">' + text +
      '<div class="activity-meta"><span>' + esc(e.when) + '</span><span>' + esc(e.time) + '</span>' +
      '<span class="activity-kind">' + esc(ACTIVITY_LABELS[e.kind] || e.kind) + '</span></div>' +
      '</div></div>';
  }

  function accessPanel() {
    const users = (state.access && state.access.users) || [];
    const owner = state.session.authDisabled ||
      (state.access.owner && state.session.user &&
        state.access.owner.toLowerCase() === state.session.user.toLowerCase());
    const chips = users.map((user) => {
      const isOwner = state.access.owner && user.toLowerCase() === state.access.owner.toLowerCase();
      return '<span class="access-chip' + (isOwner ? ' access-chip--owner' : '') + '">' +
        ic(isOwner ? 'user' : 'users') + '<span>' + esc(user) + '</span>' +
        (isOwner || !owner ? '' : '<button class="pf-v6-c-button pf-m-plain pf-m-small access-chip__remove" type="button" aria-label="Remove ' +
          esc(user) + '" data-action="access-revoke" data-name="' + esc(user) + '">' + ic('times') + '</button>') +
        '</span>';
    }).join('');
    const form = owner
      ? '<form class="access-form" data-action="access-grant-form">' +
        '<input class="pf-v6-c-form-control" id="access-username" type="text" placeholder="GitHub username" ' +
        'autocomplete="off" aria-label="GitHub username">' +
        '<button class="pf-v6-c-button pf-m-secondary" type="button" data-action="access-grant">' +
        '<span class="pf-v6-c-button__text">Grant access</span></button></form>'
      : '<p class="muted access-note">Only the namespace owner can grant access.</p>';
    return '<section class="ov-panel"><div class="ov-panel__head"><h3 class="ov-panel__title">Namespace access</h3>' +
      '<span class="muted">' + esc(state.access.namespace || PROJECT) + '</span></div>' +
      '<div class="ov-panel__body">' +
      '<p class="muted access-note">Members of the GitHub organization you invite can sign in and manage agents in this namespace.</p>' +
      '<div class="access-chips">' + (chips || '<span class="muted">No access grants yet.</span>') + '</div>' +
      form + '</div></section>';
  }

  function renderOverview() {
    const total = AGENTS.length;
    const runtime = { running: 0, starting: 0, hibernated: 0, quarantined: 0 };
    AGENTS.forEach((a) => { runtime[a.runtime] = (runtime[a.runtime] || 0) + 1; });
    const quarantined = quarantinedAgents();
    const ready = AGENTS.filter((a) => a.phase.key === 'scheduled').length;

    const stat = (icon, label, value, sub) =>
      '<div class="ov-stat"><div class="ov-stat__label">' + ic(icon) + '<span>' + esc(label) + '</span></div>' +
      '<div class="ov-stat__value">' + esc(value) + '</div><div class="ov-stat__sub">' + esc(sub) + '</div></div>';

    const pct = (n) => Math.round((n / Math.max(1, total)) * 100);
    const runtimeRows = [
      ['Running', runtime.running, 'ok'],
      ['Starting', runtime.starting, 'info'],
      ['Offloaded', runtime.hibernated, 'muted'],
      ['Quarantined', runtime.quarantined, 'warning'],
    ].map(([label, count, tone]) =>
      '<div class="ov-runtime-row"><span class="ov-runtime-label">' + esc(label) + '</span>' +
      '<span class="ov-runtime-bar"><span class="ov-runtime-fill ov-runtime-fill--' + tone + '" style="width:' + pct(count) + '%"></span></span>' +
      '<span class="ov-runtime-count">' + esc(count) + '</span></div>').join('');

    const attention = [];
    quarantined.forEach((a) => {
      attention.push('<li><span class="ov-dot ov-dot--warning"></span><span class="ov-attention-text">' +
        '<button class="activity-text activity-text--link" type="button" data-action="agent-open" data-name="' + esc(a.name) + '">' + esc(a.name) + '</button>' +
        ' is quarantined — ' + esc(a.quarantineReason || 'policy violation') + '</span>' +
        '<button class="pf-v6-c-button pf-m-link pf-m-inline" type="button" data-action="agent-release" data-name="' + esc(a.name) + '">Release</button></li>');
    });
    if (!GATEWAY.reachable) {
      attention.push('<li><span class="ov-dot ov-dot--warning"></span><span class="ov-attention-text">' +
        'OpenShell gateway is not reachable at ' + esc(GATEWAY.address || 'openshell') + '</span></li>');
    }
    if (!POLICIES.length) {
      attention.push('<li><span class="ov-dot ov-dot--info"></span><span class="ov-attention-text">' +
        'No sandbox policies are installed; agents cannot be created</span></li>');
    }
    if (!attention.length) {
      attention.push('<li><span class="ov-dot ov-dot--ok"></span><span class="ov-attention-text">No agents or policies need attention.</span></li>');
    }

    const recent = ACTIVITY.slice(0, 6).map((e) => activityItem(e, true)).join('');

    return '<div class="console-mb-md">' +
        '<h2 class="console-page-title" style="font-size:1.15rem">Platform overview</h2>' +
        '<p class="muted" style="margin:.25rem 0 0">Agents, sandboxes and policies in <strong>' + esc(PROJECT) + '</strong> · ' + esc(REGION) + '.</p>' +
      '</div>' +
      '<div class="ov-actions">' +
        '<button class="pf-v6-c-button pf-m-primary" type="button" data-action="open-wizard"><span class="pf-v6-c-button__text">Create agent</span></button>' +
        '<button class="pf-v6-c-button pf-m-secondary" type="button" data-action="tab" data-tab="playground"><span class="pf-v6-c-button__text">Open playground</span></button>' +
        '<button class="pf-v6-c-button pf-m-secondary" type="button" data-action="open-quarantine"><span class="pf-v6-c-button__text">Quarantine' + (quarantined.length ? ' (' + quarantined.length + ')' : '') + '</span></button>' +
      '</div>' +
      '<div class="ov-stats">' +
        stat('robot', 'Agents', total, runtime.running + ' running · ' + runtime.hibernated + ' offloaded') +
        stat('ship', 'Sandboxes', total, ready + ' ready · ' + runtime.starting + ' starting') +
        stat('shield-alt', 'Policies', POLICIES.length, GATEWAY.reachable ? 'gateway reachable' : 'gateway unreachable') +
        stat('warning-triangle', 'Quarantined', quarantined.length, 'blocked by enforcement') +
      '</div>' +
      '<div class="overview-columns">' +
        '<div class="ov-col">' +
          '<section class="ov-panel"><div class="ov-panel__head"><h3 class="ov-panel__title">Agents by runtime</h3>' +
            '<span class="muted">' + total + ' total</span></div>' +
            '<div class="ov-panel__body">' + runtimeRows + '</div></section>' +
          '<section class="ov-panel"><div class="ov-panel__head"><h3 class="ov-panel__title">Needs attention</h3></div>' +
            '<div class="ov-panel__body"><ul class="ov-attention">' + attention.join('') + '</ul></div></section>' +
          accessPanel() +
        '</div>' +
        '<section class="ov-panel ov-panel--flush"><div class="ov-panel__head"><h3 class="ov-panel__title">Recent activity</h3>' +
          '<button class="pf-v6-c-button pf-m-link pf-m-small" type="button" data-action="tab" data-tab="activity">View all</button></div>' +
          '<div class="activity-list activity-list--embedded">' + (recent || '<p class="muted activity-empty">No activity yet.</p>') + '</div></section>' +
      '</div>';
  }

  function renderActivity() {
    const counts = {};
    ACTIVITY.forEach((e) => { counts[e.kind] = (counts[e.kind] || 0) + 1; });
    const summary = Object.keys(ACTIVITY_LABELS)
      .filter((k) => counts[k])
      .map((k) => counts[k] + ' ' + ACTIVITY_LABELS[k].toLowerCase())
      .join(' · ');
    return '<div class="activity-head">' +
        '<div><h2 class="console-page-title" style="font-size:1.15rem">Activity feed</h2>' +
        '<p class="muted" style="margin:.25rem 0 0">Agent, policy, playground and skill events in ' + esc(PROJECT) + '. Actions you take appear here immediately.</p></div>' +
        '<span class="log-live">live</span>' +
      '</div>' +
      '<div class="activity-summary">' + ACTIVITY.length + ' events · ' + (summary || 'none yet') + '</div>' +
      (ACTIVITY.length
        ? '<div class="activity-list">' + ACTIVITY.map((e) => activityItem(e)).join('') + '</div>'
        : '<div class="pf-v6-c-empty-state pf-m-sm"><div class="pf-v6-c-empty-state__content">' +
          '<div class="pf-v6-c-empty-state__header"><div class="pf-v6-c-empty-state__icon">' + ic('info-alt') + '</div>' +
          '<div class="pf-v6-c-empty-state__title"><h4 class="pf-v6-c-empty-state__title-text">No activity yet</h4></div></div>' +
          '<div class="pf-v6-c-empty-state__body">Agent, policy and playground events appear here as they happen.</div>' +
          '</div></div>');
  }

  /* ------------------------------------------------------------- agents ---- */

  function sortTh(col, text) {
    const active = state.agents.sortBy === col;
    const dir = state.agents.sortDir;
    const dirIcon = active ? (dir === 'asc' ? 'arrow-up' : 'arrow-down') : 'sort';
    return '<th class="pf-v6-c-table__th pf-v6-c-table__sort' + (active ? ' pf-m-selected' : '') + '" scope="col" aria-sort="' +
      (active ? (dir === 'asc' ? 'ascending' : 'descending') : 'none') + '">' +
      '<button class="pf-v6-c-table__button" type="button" data-action="sort" data-col="' + col + '">' +
      '<span class="pf-v6-c-table__button-content"><span class="pf-v6-c-table__text">' + esc(text) + '</span>' +
      '<span class="pf-v6-c-table__sort-indicator">' + ic(dirIcon) + '</span></span></button></th>';
  }

  function pagination(rows, total) {
    const pageSize = state.agents.pageSize;
    const pages = Math.max(1, Math.ceil(total / pageSize));
    const page = Math.min(state.agents.page, pages);
    const from = total === 0 ? 0 : (page - 1) * pageSize + 1;
    const to = Math.min(page * pageSize, total);
    const btn = (action, icon, disabled, label) =>
      '<div class="pf-v6-c-pagination__nav-control"><button class="pf-v6-c-button pf-m-plain" type="button" ' +
      (disabled ? 'disabled ' : '') + 'data-action="' + action + '" aria-label="' + label + '">' +
      '<span class="pf-v6-c-button__icon">' + ic(icon) + '</span></button></div>';

    return '<div class="pf-v6-c-pagination console-pagination">' +
      '<div class="pf-v6-c-pagination__total-items"><b>' + from + ' - ' + to + '</b>&nbsp;of&nbsp;<b>' + total + '</b></div>' +
      '<div class="pf-v6-c-pagination__page-menu">' +
      '<button class="pf-v6-c-menu-toggle pf-m-text pf-m-plain" type="button" data-action="page-size-menu">' +
      '<span class="pf-v6-c-menu-toggle__text"><b>' + from + ' - ' + to + '</b>&nbsp;of&nbsp;<b>' + total + '</b></span>' +
      '<span class="pf-v6-c-menu-toggle__controls"><span class="pf-v6-c-menu-toggle__toggle-icon">' + ic('caret-down') + '</span></span></button>' +
      '</div>' +
      '<nav class="pf-v6-c-pagination__nav" aria-label="Pagination">' +
      btn('page-first', 'angle-double-left', page <= 1, 'Go to first page') +
      btn('page-prev', 'angle-left', page <= 1, 'Go to previous page') +
      '<div class="pf-v6-c-pagination__nav-page-select">' +
      '<span class="pf-v6-c-form-control"><input type="number" min="1" max="' + pages + '" value="' + page + '" data-action="page-input" aria-label="Current page"></span>' +
      '<span>of ' + pages + '</span></div>' +
      btn('page-next', 'angle-right', page >= pages, 'Go to next page') +
      btn('page-last', 'angle-double-right', page >= pages, 'Go to last page') +
      '</nav></div>';
  }

  function renderAgents() {
    const rows = filteredAgents();
    const total = rows.length;
    const pages = Math.max(1, Math.ceil(total / state.agents.pageSize));
    if (state.agents.page > pages) state.agents.page = pages;
    const start = (state.agents.page - 1) * state.agents.pageSize;
    const visible = rows.slice(start, start + state.agents.pageSize);

    const phaseName = state.agents.phase === 'all' ? 'All' :
      (PHASES[state.agents.phase] ? PHASES[state.agents.phase].label : state.agents.phase);

    const toolbar =
      '<div class="pf-v6-c-toolbar console-toolbar">' +
      '<div class="pf-v6-c-toolbar__content"><div class="pf-v6-c-toolbar__content-section">' +
      '<div class="pf-v6-c-toolbar__group pf-m-filter-group">' +
      '<div class="pf-v6-c-toolbar__item"><div class="pf-v6-c-input-group">' +
      '<div class="pf-v6-c-input-group__item">' +
      '<button class="pf-v6-c-menu-toggle" type="button" data-action="filter-key-menu">' +
      '<span class="pf-v6-c-menu-toggle__text">Name</span>' +
      '<span class="pf-v6-c-menu-toggle__controls"><span class="pf-v6-c-menu-toggle__toggle-icon">' + ic('caret-down') + '</span></span></button>' +
      '</div>' +
      '<div class="pf-v6-c-input-group__item pf-m-fill"><div class="pf-v6-c-text-input-group">' +
      '<div class="pf-v6-c-text-input-group__main pf-m-icon"><span class="pf-v6-c-text-input-group__text">' +
      '<span class="pf-v6-c-text-input-group__icon">' + ic('search') + '</span>' +
      '<input class="pf-v6-c-text-input-group__text-input" id="agent-filter" type="text" placeholder="Filter by name" value="' + esc(state.agents.filter) + '">' +
      '</span></div></div></div></div></div>' +
      '<div class="pf-v6-c-toolbar__item">' +
      '<button class="pf-v6-c-menu-toggle' + (state.agents.phase !== 'all' ? ' pf-m-expanded' : '') + '" type="button" data-action="phase-menu">' +
      '<span class="pf-v6-c-menu-toggle__text">Phase: ' + esc(phaseName) + '</span>' +
      '<span class="pf-v6-c-menu-toggle__controls"><span class="pf-v6-c-menu-toggle__toggle-icon">' + ic('caret-down') + '</span></span></button>' +
      '</div></div>' +
      '<div class="pf-v6-c-toolbar__group pf-m-align-end">' + pagination(rows, total) + '</div>' +
      '</div></div></div>';

    const table = buildAgentsTable(visible);
    const drawer = state.selected
      ? drawerWrap(table)
      : table;

    return toolbar + '<div id="agents-results">' + drawer + pagination(rows, total) + '</div>';
  }

  function drawerWrap(table) {
    return '<div class="pf-v6-c-drawer pf-m-expanded console-drawer"><div class="pf-v6-c-drawer__main">' +
      '<div class="pf-v6-c-drawer__content"><div class="pf-v6-c-drawer__body">' + table + '</div></div>' +
      '<div class="pf-v6-c-drawer__panel">' + drawerPanel(agentByName(state.selected)) + '</div>' +
      '</div></div>';
  }

  function drawerPanel(agent) {
    if (!agent) return '';
    const quarantined = agent.phase.key === 'quarantined';
    const steps = quarantined
      ? [['success', 'Requested'], ['success', 'Scheduled'], ['success', 'Sandbox ready'], ['current', 'Quarantined']]
      : agent.phase.key === 'offloaded'
        ? [['success', 'Requested'], ['success', 'Scheduled'], ['success', 'Sandbox ready'], ['success', 'Running'], ['current', 'Offloaded (idle)']]
        : [['success', 'Requested'], ['success', 'Scheduled'], ['success', 'Sandbox ready'], ['current', 'Running']];

    const stepper = '<ol class="pf-v6-c-progress-stepper pf-m-vertical">' +
      steps.map((s) => '<li class="pf-v6-c-progress-stepper__step pf-m-' + s[0] + '">' +
        '<div class="pf-v6-c-progress-stepper__step-connector"><span class="pf-v6-c-progress-stepper__step-icon">' +
        (s[0] === 'success' ? ic('check-circle') : ic('in-progress')) + '</span></div>' +
        '<div class="pf-v6-c-progress-stepper__step-main"><div class="pf-v6-c-progress-stepper__step-title">' + s[1] + '</div></div>' +
        '</li>').join('') + '</ol>';

    const dl = (term, value) => '<div class="pf-v6-c-description-list__group">' +
      '<dt class="pf-v6-c-description-list__term"><span class="pf-v6-c-description-list__text">' + term + '</span></dt>' +
      '<dd class="pf-v6-c-description-list__description"><div class="pf-v6-c-description-list__text">' + value + '</div></dd></div>';

    const rt = agentRuntimeInfo(agent);
    const logs = agentSessionLogs(agent);
    const memPct = Math.max(0, Math.min(100, Math.round((rt.mem / rt.memLimit) * 100)));
    const dotClass = rt.health.tone === 'ok' ? '' : ' runtime-health__dot--' + rt.health.tone;
    const metric = (label, value, sub, pct, warn) =>
      '<div class="rt-metric"><div class="rt-metric__label">' + label + '</div>' +
      '<div class="rt-metric__value">' + value + '</div>' +
      (pct == null ? '' : '<div class="rt-meter' + (warn ? ' rt-meter--warning' : '') + '">' +
        '<span style="width:' + pct + '%"></span></div>') +
      '<div class="rt-metric__sub">' + sub + '</div></div>';

    const runtime =
      '<div class="drawer-section"><h3>Runtime</h3>' +
      '<div class="runtime-grid">' +
      metric('CPU', rt.cpu + '%', rt.running ? 'of 1 vCPU' : rt.starting ? 'provisioning' : 'sandbox not running', rt.cpu, rt.cpu > 60) +
      metric('Memory', rt.mem + ' MiB', 'of ' + rt.memLimit + ' MiB', memPct, memPct > 80) +
      metric('Restarts', String(rt.restarts), 'last 24h') +
      metric('Heartbeat', rt.heartbeat, rt.running ? 'probe healthy' : 'last check') +
      '</div>' +
      '<dl class="pf-v6-c-description-list pf-m-compact">' +
      dl('State', '<span class="runtime-health"><span class="runtime-health__dot' + dotClass + '"></span>' +
        esc(rt.health.label) + '</span> · <span class="mono">' + esc(agent.runtime) + '</span>') +
      '</dl></div>';

    const sandboxDetails =
      '<div class="drawer-section"><h3>Sandbox details</h3><dl class="pf-v6-c-description-list pf-m-compact">' +
      dl('Sandbox ID', '<span class="mono">' + esc(rt.sandboxId) + '</span>') +
      dl('Session', '<span class="mono">' + esc(rt.sessionId) + '</span>') +
      dl('Uptime', esc(rt.uptime)) +
      dl('Endpoint', '<span class="mono" style="word-break:break-all">' + esc(rt.endpoint) + '</span>') +
      '</dl></div>';

    const logLines = logs.map((l) =>
      '<div class="log-line log-line--' + l.level.toLowerCase() + '">' +
      '<span class="log-line__time">' + l.time + '</span>' +
      '<span class="log-line__level">' + l.level + '</span>' +
      '<span class="log-line__src">' + l.src + '</span>' +
      '<span class="log-line__msg">' + esc(l.msg) + '</span></div>').join('');

    const sessionLogs =
      '<div class="drawer-section"><h3>Session logs <span class="log-live">live</span></h3>' +
      '<div class="log-viewer">' +
      '<div class="log-viewer__bar"><span class="mono">' + esc(rt.sessionId) + '</span>' +
      '<span>last 30m · ' + logs.length + ' lines</span></div>' +
      '<div class="log-lines" role="log" aria-label="Session logs for ' + esc(agent.name) + '">' + logLines + '</div>' +
      '</div></div>';

    return '<div class="pf-v6-c-drawer__head">' +
      '<div class="drawer-head-main">' + avatar('I', 'agent') + '<span>' + esc(agent.name) + '</span>' +
      (quarantined ? '<span class="pf-v6-c-label pf-m-compact pf-m-orange pf-m-outline"><span class="pf-v6-c-label__content"><span class="pf-v6-c-label__text">Quarantined</span></span></span>' : '') +
      '</div>' +
      '<div class="pf-v6-c-drawer__actions"><div class="pf-v6-c-drawer__close">' +
      '<button class="pf-v6-c-button pf-m-plain" type="button" data-action="drawer-close" aria-label="Close panel">' +
      '<span class="pf-v6-c-button__icon">' + ic('times') + '</span></button>' +
      '</div></div></div>' +
      '<div class="pf-v6-c-drawer__body">' +
      '<div class="drawer-actions">' +
      (quarantined
        ? '<button class="pf-v6-c-button pf-m-primary pf-m-small" type="button" data-action="agent-release" data-name="' + esc(agent.name) + '">' +
          '<span class="pf-v6-c-button__icon">' + ic('play') + '</span><span class="pf-v6-c-button__text">Release from quarantine</span></button>'
        : (agent.runtime === 'hibernated'
          ? '<button class="pf-v6-c-button pf-m-primary pf-m-small" type="button" data-action="agent-resume" data-name="' + esc(agent.name) + '">' +
            '<span class="pf-v6-c-button__icon">' + ic('play') + '</span><span class="pf-v6-c-button__text">Resume</span></button>'
          : '<button class="pf-v6-c-button pf-m-secondary pf-m-small" type="button" data-action="agent-hibernate" data-name="' + esc(agent.name) + '">' +
            '<span class="pf-v6-c-button__icon">' + ic('asleep') + '</span><span class="pf-v6-c-button__text">Hibernate now</span></button>') +
        '<button class="pf-v6-c-button pf-m-secondary pf-m-small" type="button" data-action="agent-quarantine" data-name="' + esc(agent.name) + '">' +
        '<span class="pf-v6-c-button__icon">' + ic('warning-triangle') + '</span><span class="pf-v6-c-button__text">Quarantine</span></button>') +
      '<button class="pf-v6-c-button pf-m-secondary pf-m-small" type="button" data-action="agent-restart" data-name="' + esc(agent.name) + '"' + (quarantined ? ' disabled' : '') + '>' +
      '<span class="pf-v6-c-button__icon">' + ic('sync-alt') + '</span><span class="pf-v6-c-button__text">Restart sandbox</span></button>' +
      '</div>' +
      (quarantined
        ? '<div class="pf-v6-c-alert pf-m-warning pf-m-inline console-mb-md"><div class="pf-v6-c-alert__icon">' + ic('warning-triangle') + '</div>' +
          '<p class="pf-v6-c-alert__title"><span class="pf-v6-screen-reader">Warning alert:</span>Containment is enforced</p>' +
          '<div class="pf-v6-c-alert__description">The Deployment is scaled to zero and the agent NetworkPolicy denies all ingress and egress. ' +
          'Releasing restores the workload under policy v' + esc(agent.policyRevision || 1) + '.</div></div>' : '') +
      (agent.build ? (() => {
        const b = agent.build;
        const tone = b.status === 'failed' ? 'danger' : b.status === 'succeeded' ? 'success' : 'info';
        const label = b.status === 'succeeded' ? 'Succeeded'
          : b.status === 'failed' ? 'Failed'
            : b.status === 'provisioning' ? 'Provisioning' : 'Building';
        const taskRows = (b.tasks || []).map((t) => {
          const st = String(t.status || '').toLowerCase();
          const icon = st === 'succeeded' ? 'check-circle' : st === 'failed' ? 'exclamation-circle' : 'in-progress';
          return '<li class="build-task build-task--' + esc(st) + '">' +
            '<span class="build-task__icon">' + ic(icon) + '</span>' +
            '<span class="build-task__name">' + esc(t.name) + '</span>' +
            '<span class="build-task__status">' + esc(t.status) + '</span></li>';
        }).join('');
        return '<div class="drawer-section"><h3>Build ' +
          '<span class="pf-v6-c-label pf-m-compact pf-m-' + tone + ' pf-m-outline"><span class="pf-v6-c-label__content">' +
          '<span class="pf-v6-c-label__text">' + esc(label) + '</span></span></span></h3>' +
          '<dl class="pf-v6-c-description-list pf-m-compact">' +
          dl('PipelineRun', '<span class="mono">' + esc(b.pipelineRun || '—') + '</span>') +
          dl('Image', '<span class="mono" style="word-break:break-all">' + esc(b.image || '—') + '</span>') +
          dl('Digest', '<span class="mono" style="word-break:break-all">' + esc(b.digest || '—') + '</span>') +
          '</dl>' +
          (taskRows ? '<ol class="build-tasks">' + taskRows + '</ol>' : '') +
          (b.message ? '<p class="build-message' + (b.status === 'failed' ? ' build-message--error' : '') + '">' + esc(b.message) + '</p>' : '') +
          '</div>';
      })() : '') +
      runtime +
      sessionLogs +
      sandboxDetails +
      '<div class="drawer-section"><h3>Lifecycle</h3>' + stepper + '</div>' +
      '<div class="drawer-section"><h3>Placement</h3><dl class="pf-v6-c-description-list pf-m-compact">' +
      dl('Sandbox', esc(agent.sandbox) + (agent.sandbox === 'Tidepool' ? ' · session-scoped memory' : ' · namespace isolation')) +
      dl('Isolation', esc(agentIsolation(agent))) +
      dl('Idle policy', esc(agent.idlePolicy || 'Offload after 15m idle')) +
      dl('Last active', esc(agent.lastActive)) +
      '</dl></div>' +
      '<div class="drawer-section"><h3>Policy</h3><dl class="pf-v6-c-description-list pf-m-compact">' +
      dl('Policy', esc(agentPolicyName(agent)) + (agent.policy ? ' <span class="muted mono">(' + esc(agent.policy) + ')</span>' : '')) +
      dl('Revision', labelHtml('v' + esc(agent.policyRevision || 1), 'blue', true)) +
      dl('Egress', egressLabel(agentEgress(agent))) +
      (agent.quarantineReason ? dl('Quarantine reason', '<span class="os-note-error">' + esc(agent.quarantineReason) + '</span>') : '') +
      (agent.quarantineDetail ? dl('Denied request', '<span class="mono">' + esc(agent.quarantineDetail) + '</span>') : '') +
      '</dl>' +
      '<div class="os-policy-actions">' +
      '<button class="pf-v6-c-button pf-m-link pf-m-small" type="button" data-action="agent-open-policy" data-name="' + esc(agent.name) + '">' +
      '<span class="pf-v6-c-button__text">Open policy in OpenShell</span></button>' +
      (quarantined ? '' :
        '<button class="pf-v6-c-button pf-m-link pf-m-small pf-m-danger" type="button" data-action="agent-violation" data-name="' + esc(agent.name) + '">' +
        '<span class="pf-v6-c-button__text">Report a violation (demo)</span></button>') +
      '</div></div>' +
      '<div class="drawer-section"><h3>Egress &amp; model</h3><dl class="pf-v6-c-description-list pf-m-compact">' +
      dl('Egress', egressLabel(agentEgress(agent))) +
      dl('Model', '<span class="mono">' + esc(agent.model) + '</span>') +
      '</dl></div>' +
      '<div class="drawer-section"><h3>Catalog entry</h3>' +
      '<div class="catalog-drawer">' +
      '<div class="catalog-drawer__name">' + esc(agent.templateName || agent.template || '—') + '</div>' +
      '<div class="mono muted">' + esc(agent.template || '—') + '</div>' +
      '<p class="catalog-drawer__desc">' + esc(agent.description || 'No description in the catalog.') + '</p>' +
      '</div>' +
      '<dl class="pf-v6-c-description-list pf-m-compact">' +
      dl('Image', '<span class="mono" style="word-break:break-all">' + esc(agent.image || '—') + '</span>') +
      '</dl></div>' +
      '<div class="drawer-section"><h3>Manifest</h3>' + codeBlock(manifestYaml(agentConfigFor(agent))) + '</div>' +
      '</div>';
  }

  function hashStr(value) {
    let h = 2166136261;
    for (let i = 0; i < value.length; i += 1) {
      h ^= value.charCodeAt(i);
      h = Math.imul(h, 16777619);
    }
    return h >>> 0;
  }

  function agentRuntimeInfo(agent) {
    const h = hashStr(agent.name);
    const running = agent.runtime === 'running';
    const starting = agent.runtime === 'starting';
    const asleep = agent.runtime === 'hibernated';
    const quarantined = agent.runtime === 'quarantined';
    const suspended = agent.runtime === 'suspended' || quarantined;
    const cpu = running ? 4 + (h % 32) : starting ? 38 + (h % 22) : 0;
    const mem = running ? 180 + (h % 470) : starting ? 90 + (h % 60) : asleep || quarantined ? 0 : 140 + (h % 90);
    const memLimit = 1024;
    const restarts = suspended ? 0 : h % 4;
    const uptime = asleep || quarantined ? '—' : starting ? '< 1m' : (1 + (h % 9)) + 'h ' + (h % 60) + 'm';
    const heartbeat = running ? (2 + (h % 9)) + 's ago' : starting ? 'just now'
      : asleep || quarantined ? (1 + (h % 4)) + 'h ago' : '38m ago';
    const sandboxId = 'sbx-' + h.toString(36).padStart(7, '0').slice(-7);
    const sessionId = 'sess-' + ((h ^ 0x85ebca6b) >>> 0).toString(36).slice(0, 8);
    const health = running ? { label: 'Healthy', tone: 'ok' }
      : starting ? { label: 'Progressing', tone: 'info' }
        : asleep ? { label: 'Asleep', tone: 'info' }
          : quarantined ? { label: 'Quarantined', tone: 'warning' }
            : { label: 'Blocked', tone: 'warning' };
    return {
      cpu: cpu, mem: mem, memLimit: memLimit, restarts: restarts, uptime: uptime,
      heartbeat: heartbeat, sandboxId: sandboxId, sessionId: sessionId, health: health,
      endpoint: 'https://agent-runtime.svc.cluster.local/' + agent.name + '/.well-known/agent.json',
      snapshot: 320 + (h % 320), running: running, starting: starting, asleep: asleep,
      suspended: suspended, quarantined: quarantined, seed: h,
    };
  }

  function clockText(seconds) {
    const s = seconds % 86400;
    return [Math.floor(s / 3600), Math.floor((s % 3600) / 60), s % 60]
      .map((n) => String(n).padStart(2, '0')).join(':');
  }

  function agentSessionLogs(agent) {
    const rt = agentRuntimeInfo(agent);
    const templateName = agent.templateName || agent.template || 'none';
    let t = 13 * 3600 + 42 * 60 + (rt.seed % 50);
    const lines = [];
    const add = (level, src, msg) => {
      lines.push({ time: clockText(t), level: level, src: src, msg: msg });
      t += 4 + ((rt.seed + lines.length * 7) % 19);
    };

    add('INFO', 'runtime', 'sandbox ' + rt.sandboxId + ' admitted');
    add('INFO', 'runtime', 'image ' + (agent.image || 'unknown').split('@')[0].split('/').pop() + ' pulled (3 layers, 1.9s)');
    add('INFO', 'runtime', 'model ' + agent.model + ' loaded · ctx 128k · egress ' + agentEgress(agent));
    add('INFO', 'catalog', 'template ' + agent.template + ' resolved: ' + templateName);
    add('INFO', 'policy', 'policy ' + (agent.policy || 'none') + ' v' + (agent.policyRevision || 1) + ' admitted · ' + agentEgress(agent));
    add('INFO', 'session', 'session ' + rt.sessionId + ' opened · sandbox ' + agent.sandbox + ' · TTL 4h');

    if (rt.starting) {
      add('INFO', 'policy', 'loading policy v' + (agent.policyRevision || 1) + ' from the OpenShell gateway');
      add('WARN', 'runtime', 'readiness probe pending · admission webhook not observed');
      add('INFO', 'runtime', 'retrying sandbox start (attempt 2)');
    } else if (rt.asleep) {
      add('INFO', 'offload', 'idle 15m reached → snapshot ' + rt.snapshot + ' MiB written');
      add('INFO', 'runtime', 'sandbox paused; memory pages released');
      add('INFO', 'health', 'heartbeat stopped; wake on next request');
    } else if (rt.quarantined) {
      add('WARN', 'policy', 'DENY ' + (agent.quarantineDetail || 'outbound request') + ' (' + (agent.quarantineReason || 'policy violation') + ')');
      add('WARN', 'policy', 'violation reported to the control plane · policy v' + (agent.policyRevision || 1) + ' unchanged');
      add('ERROR', 'health', 'quarantine enforced · replicas 0 · ingress + egress denied');
    } else if (rt.suspended) {
      add('ERROR', 'health', 'workload error · agent suspended');
    } else {
      add('INFO', 'policy', agentEgress(agent) + ' egress · network policy in place');
      add('INFO', 'tool', 'POST /v1/chat → 200 · prompt transformed · 12ms');
      add('INFO', 'health', 'liveness ok · readiness ok · rss ' + rt.mem + ' MiB');
    }
    if (rt.asleep) {
      add('INFO', 'runtime', 'offload complete · snapshot retained 24h');
    } else if (rt.quarantined || rt.suspended) {
      add('WARN', 'runtime', 'agent held by runtime guard · heartbeat suppressed');
    } else if (rt.starting) {
      add('INFO', 'runtime', 'sandbox start retry 2/5 · cpu ' + rt.cpu + '%');
    } else {
      add('INFO', 'runtime', 'heartbeat ok · cpu ' + rt.cpu + '% · restarts ' + rt.restarts);
    }
    return lines;
  }

  /* --------------------------------------------------------------- code ---- */

  function codeBlock(yaml, actions) {
    return '<div class="pf-v6-c-code-block"><div class="pf-v6-c-code-block__header">' +
      '<div class="pf-v6-c-code-block__actions">' +
      '<div class="pf-v6-c-code-block__actions-item">' +
      '<button class="pf-v6-c-button pf-m-plain" type="button" data-action="copy-yaml" aria-label="Copy to clipboard">' +
      '<span class="pf-v6-c-button__icon">' + ic('copy') + '</span></button></div>' +
      '</div></div>' +
      '<div class="pf-v6-c-code-block__content"><pre class="pf-v6-c-code-block__pre"><code class="pf-v6-c-code-block__code">' +
      esc(yaml) + '</code></pre></div></div>';
  }

  function manifestYaml(cfg) {
    const lines = [
      'apiVersion: agents.openshell.io/v1alpha1',
      'kind: Agent',
      'metadata:',
      '  name: ' + cfg.name,
      '  namespace: ' + PROJECT,
      '  labels:',
      '    sandbox: ' + (cfg.sandbox === 'Tidepool' ? 'tidepool' : 'openshell'),
      '    agents.openshell.io/template: ' + (cfg.template || 'none'),
      'spec:',
      '  # The image and the UI description come from this AgentTemplate.',
      '  template: ' + (cfg.template || ''),
      '  # The SandboxPolicy that governs isolation and egress.',
      '  policy: ' + (cfg.policy || ''),
      '  model:',
      '    provider: openai-compatible',
      '    name: ' + cfg.model,
      '  idleOffloadAfter: ' + (cfg.idleOffload ? '15m' : 'never'),
      '  sandbox:',
      '    runtime: ' + (cfg.sandbox === 'Tidepool' ? 'tidepool' : 'openshell'),
      '    isolation: ' + cfg.isolation,
      '    egress: ' + cfg.egress,
      '    ttl: ' + cfg.ttl,
    ];
    if (cfg.build) {
      lines.push('  build:', '    enabled: true');
    }
    return lines.join('\n');
  }

  function agentConfigFor(agent) {
    return {
      name: agent.name,
      template: agent.template,
      policy: agent.policy,
      model: agent.model,
      sandbox: agent.sandbox,
      isolation: agentIsolation(agent),
      egress: agentEgress(agent),
      ttl: agent.ttl || '4h',
      idleOffload: agent.idlePolicy ? agent.idlePolicy !== 'Never offload' : true,
      build: !!agent.build,
    };
  }

  /* -------------------------------------------------------------- catalog --- */

  function filteredCatalog() {
    const q = state.catalogFilter.trim().toLowerCase();
    if (!q) return CATALOG.slice();
    return CATALOG.filter((c) => (
      c.displayName + ' ' + c.name + ' ' + c.description + ' ' + c.image + ' ' + (c.tags || []).join(' ')
    ).toLowerCase().includes(q));
  }

  function catalogUsage(name) {
    return AGENTS.filter((a) => a.template === name).length;
  }

  function catalogCards() {
    if (!CATALOG.length) {
      return '<div class="pf-v6-c-empty-state pf-m-sm"><div class="pf-v6-c-empty-state__content">' +
        '<div class="pf-v6-c-empty-state__header"><div class="pf-v6-c-empty-state__icon">' + ic('code') + '</div>' +
        '<div class="pf-v6-c-empty-state__title"><h4 class="pf-v6-c-empty-state__title-text">No catalog entries</h4></div></div>' +
        '<div class="pf-v6-c-empty-state__body">Install an AgentTemplate in the project to make an image available here.</div>' +
        '</div></div>';
    }
    const list = filteredCatalog();
    if (!list.length) {
      return '<div class="pf-v6-c-empty-state pf-m-sm"><div class="pf-v6-c-empty-state__content">' +
        '<div class="pf-v6-c-empty-state__header"><div class="pf-v6-c-empty-state__icon">' + ic('search') + '</div>' +
        '<div class="pf-v6-c-empty-state__title"><h4 class="pf-v6-c-empty-state__title-text">No matching entries</h4></div></div>' +
        '<div class="pf-v6-c-empty-state__body">Try a different name, tag or image.</div></div></div>';
    }
    return list.map((c) => {
      const used = catalogUsage(c.name);
      const tags = (c.tags || []).map((t) => labelHtml(t, '', true)).join(' ');
      const defaults = [
        c.defaultModel ? 'model ' + c.defaultModel : '',
        c.defaultIsolation ? 'isolation ' + c.defaultIsolation : '',
        c.defaultTTL ? 'ttl ' + c.defaultTTL : '',
        'policy chosen at build',
      ].filter(Boolean).join(' · ');
      return '<div class="pf-v6-c-card pf-m-compact skill-card">' +
        '<div class="pf-v6-c-card__title"><div class="pf-v6-c-card__title-text">' + esc(c.displayName) + '</div>' +
        '<div class="skill-card__meta"><span class="mono">' + esc(c.name) + '</span> · ' +
        used + ' agent' + (used === 1 ? '' : 's') + '</div></div>' +
        '<div class="pf-v6-c-card__body"><div class="skill-card__desc">' + esc(c.description) + '</div>' +
        '<div class="catalog-image mono">' + esc(c.image) + '</div>' +
        '<div class="catalog-defaults muted">' + esc(defaults || 'no defaults declared') + '</div>' +
        (tags ? '<div class="drawer-label-group catalog-tags">' + tags + '</div>' : '') +
        '</div>' +
        '<div class="pf-v6-c-card__footer"><div class="skill-card__footer">' +
        '<span class="mono muted">port ' + esc(c.port) + '</span>' +
        '<button class="pf-v6-c-button pf-m-secondary pf-m-small" type="button" data-action="catalog-create" data-template="' + esc(c.name) + '">' +
        '<span class="pf-v6-c-button__text">Create agent</span></button>' +
        '</div></div></div>';
    }).join('');
  }

  function renderCatalog() {
    return '<div class="console-mb-md"><h2 class="console-page-title" style="font-size:1.15rem">Agent catalog</h2>' +
      '<p class="muted" style="margin:.25rem 0 0;font-size:.875rem">' +
      'Each entry is an AgentTemplate: the image an agent runs, the name and description the console shows, ' +
      'and the defaults the wizard starts from. Creating an agent never sends an image from the browser.</p></div>' +
      '<div class="pf-v6-c-toolbar console-toolbar console-mb-md"><div class="pf-v6-c-toolbar__content">' +
      '<div class="pf-v6-c-toolbar__content-section">' +
      '<div class="pf-v6-c-toolbar__item console-filter-input"><div class="pf-v6-c-text-input-group">' +
      '<div class="pf-v6-c-text-input-group__main pf-m-icon"><span class="pf-v6-c-text-input-group__text">' +
      '<span class="pf-v6-c-text-input-group__icon">' + ic('search') + '</span>' +
      '<input class="pf-v6-c-text-input-group__text-input" id="catalog-filter" type="search" placeholder="Filter catalog" value="' + esc(state.catalogFilter) + '" aria-label="Filter catalog">' +
      '</span></div></div></div>' +
      '<div class="pf-v6-c-toolbar__group pf-m-align-end"><span class="muted" id="catalog-count">' + filteredCatalog().length + (filteredCatalog().length === 1 ? ' entry' : ' entries') + '</span></div>' +
      '</div></div></div>' +
      '<div class="skill-grid" id="catalog-grid">' + catalogCards() + '</div>';
  }

  function rerenderCatalog() {
    const grid = $('#catalog-grid');
    if (!grid) { renderTabBody(); return; }
    grid.innerHTML = catalogCards();
    const count = $('#catalog-count');
    if (count) count.textContent = filteredCatalog().length + (filteredCatalog().length === 1 ? ' entry' : ' entries');
  }

  /* ---------------------------------------------------------- playground --- */

  function newPlayground() {
    return {
      agent: 'freestyle',
      model: 'gpt-4o-mini',
      messages: [],
      pending: false,
      draft: '',
      run: 0,
    };
  }

  function pgAgentLabel(pg) {
    return pg.agent === 'freestyle' ? 'freestyle session' : pg.agent;
  }

  function pgMessage(m) {
    if (m.role === 'user') {
      return '<div class="pg-msg pg-msg--user"><div class="pg-msg__bubble">' + esc(m.text) + '</div>' +
        '<span class="avatar avatar--user" aria-hidden="true">RC</span></div>';
    }
    if (m.role === 'tool') {
      return '<div class="pg-tool"><div class="pg-tool__head">' + ic('code') +
        '<span class="mono">' + esc(m.name) + '</span><span class="muted">' + esc(m.detail) + '</span></div>' +
        '<div class="pg-tool__body mono">' + esc(m.text) + '</div></div>';
    }
    if (m.role === 'blocked') {
      return '<div class="pg-msg"><span class="avatar avatar--agent" aria-hidden="true">A</span>' +
        '<div class="pg-msg__bubble pg-msg__bubble--blocked">' +
        '<div class="pg-blocked-title">' + ic('warning-triangle') + ' Blocked by sandbox policy</div>' +
        '<div class="mono pg-blocked-request">' + esc(m.text) + '</div>' +
        '<div class="muted">A run-time policy violation quarantines the agent: replicas go to zero and all traffic is denied. ' +
        'Release it after review.</div>' +
        '<button class="pf-v6-c-button pf-m-link pf-m-small" type="button" data-action="open-quarantine">' +
        '<span class="pf-v6-c-button__text">Open quarantine</span></button></div></div>';
    }
    if (m.role === 'error') {
      return '<div class="pg-msg"><span class="avatar avatar--agent" aria-hidden="true">A</span>' +
        '<div class="pg-msg__bubble pg-msg__bubble--blocked">' +
        '<div class="pg-blocked-title">' + ic('warning-triangle') + ' Request failed</div>' +
        '<div class="muted">' + esc(m.text) + '</div></div></div>';
    }
    return '<div class="pg-msg"><span class="avatar avatar--agent" aria-hidden="true">A</span><div>' +
      '<div class="pg-msg__meta">' + esc(m.agent || pgAgentLabel(state.playground)) + ' · ' +
      esc(state.playground.model) + '</div>' +
      '<div class="pg-msg__bubble">' + esc(m.text) + '</div>' +
      (m.detail ? '<div class="pg-msg__detail mono">' + esc(m.detail) + '</div>' : '') +
      '</div></div>';
  }

  function scrollPgTranscript() {
    const transcript = $('#pg-transcript');
    if (transcript) transcript.scrollTop = transcript.scrollHeight;
  }

  // The prompt goes browser → API → agent Service. The agent's own pod does the
  // work, so the reply proves the Deployment and Service are live.
  function sendPlayground() {
    const pg = state.playground;
    const text = (pg.draft || '').trim();
    if (!text || pg.pending) return;
    pg.messages.push({ role: 'user', text: text });
    pg.draft = '';
    pg.pending = true;
    pg.run = (pg.run || 0) + 1;
    const run = pg.run;
    renderTabBody();
    scrollPgTranscript();

    const finish = () => {
      if (state.playground !== pg || pg.run !== run) return;
      pg.pending = false;
      if (state.tab !== 'playground') return;
      renderTabBody();
      scrollPgTranscript();
      const input = $('#pg-input');
      if (input) input.focus();
    };

    if (pg.agent === 'freestyle') {
      setTimeout(() => {
        if (state.playground !== pg || pg.run !== run) return;
        pg.messages.push({
          role: 'agent',
          text: 'Choose an agent first. Freestyle has no workload in this POC: an agent is a Deployment with a Service, ' +
            'and the API proxies your prompt to that Service.',
        });
        finish();
      }, 150);
      return;
    }

    // The API performs the desiredState=Running wake and the readiness wait;
    // the browser must not patch the Agent directly.
    API.chat(pg.agent, text)
      .then((res) => {
        if (state.playground !== pg || pg.run !== run) return;
        const d = (res && res.details) || {};
        const detail = [
          d.hostname ? 'pod ' + d.hostname : '',
          d.sha256 ? 'sha256 ' + d.sha256 : '',
          d.policy ? 'policy ' + d.policy + (d.policyRev ? ' v' + d.policyRev : '') : '',
          d.uptime ? 'uptime ' + d.uptime : '',
        ].filter(Boolean).join(' · ');
        pg.messages.push({
          role: 'agent',
          agent: res && res.displayName ? res.displayName : pg.agent,
          text: (res && res.reply) || JSON.stringify(res),
          detail: detail,
        });
      })
      .catch((err) => {
        if (state.playground !== pg || pg.run !== run) return;
        pg.messages.push({ role: 'error', text: String(err && err.message ? err.message : err) });
      })
      .finally(() => {
        finish();
        if (state.playground !== pg || pg.run !== run) return;
        // The API may have woken the Agent; refresh the authoritative row.
        refreshLive({ quiet: true }).catch(() => {});
      });
  }

  function renderPlayground() {
    const pg = state.playground;
    const agentOptions = ['freestyle'].concat(AGENTS.map((a) => a.name));
    const selected = pg.agent === 'freestyle' ? null : AGENTS.find((a) => a.name === pg.agent);
    const tpl = selected ? catalogByName(selected.template) : null;
    const examples = (selected && selected.examples && selected.examples.length)
      ? selected.examples
      : (tpl && tpl.examples && tpl.examples.length)
        ? tpl.examples
        : ['hello open shift', 'the quick brown fox jumps over the lazy dog'];

    const transcript = pg.messages.length
      ? pg.messages.map(pgMessage).join('')
      : '<div class="pf-v6-c-empty-state pf-m-sm"><div class="pf-v6-c-empty-state__content">' +
        '<div class="pf-v6-c-empty-state__header"><div class="pf-v6-c-empty-state__icon">' + ic('terminal') + '</div>' +
        '<div class="pf-v6-c-empty-state__title"><h4 class="pf-v6-c-empty-state__title-text">Start a session</h4></div></div>' +
        '<div class="pf-v6-c-empty-state__body">Pick an agent and send a prompt. The API forwards it to the agent\'s ' +
        'Service, so the reply comes from the running pod — not from the browser.</div></div></div>';

    const typing = pg.pending
      ? '<div class="pg-msg"><span class="avatar avatar--agent" aria-hidden="true">A</span>' +
        '<div class="pg-typing" aria-label="Agent is working"><span></span><span></span><span></span></div></div>'
      : '';

    const chat = '<div class="pf-v6-c-card playground-chat"><div class="pf-v6-c-card__title">' +
      '<div class="pf-v6-c-card__title-text">Agent playground</div>' +
      '<div class="skill-card__meta">' + esc(pgAgentLabel(pg)) + ' · ' + esc(pg.model) +
      (tpl ? ' · ' + esc(tpl.displayName) : '') + '</div></div>' +
      '<div class="pf-v6-c-card__body">' +
      '<div class="pg-transcript" id="pg-transcript">' + transcript + typing + '</div>' +
      '<div class="pg-examples">' + examples.map((e) =>
        '<button class="pf-v6-c-button pf-m-link pf-m-inline pf-m-small" type="button" data-action="pg-example" data-value="' + esc(e) + '">' +
        '<span class="pf-v6-c-button__text">' + esc(e) + '</span></button>').join('') + '</div>' +
      '<div class="pg-composer">' +
      '<textarea class="pg-input" id="pg-input" rows="2" placeholder="Ask the agent to do something…" aria-label="Prompt">' + esc(pg.draft) + '</textarea>' +
      '<button class="pf-v6-c-button pf-m-primary" type="button" data-action="pg-send"' + (pg.pending ? ' disabled' : '') + '>' +
      '<span class="pf-v6-c-button__text">' + (pg.pending ? 'Waiting…' : 'Send') + '</span></button></div>' +
      '<div class="muted pg-hint">Enter sends · Shift+Enter adds a line' +
      (selected ? ' · offloaded agents wake on the first prompt' : '') + '</div>' +
      '</div></div>';

    const templateInfo = selected
      ? '<div class="pg-template">' +
        '<div class="pg-template__name">' + esc(selected.templateName || selected.template) + '</div>' +
        '<div class="mono muted">' + esc(selected.template) + '</div>' +
        '<p class="muted">' + esc(selected.description || 'No description in the catalog.') + '</p>' +
        '<div class="mono catalog-image">' + esc(selected.image || '—') + '</div>' +
        '</div>'
      : '<p class="muted">Freestyle has no workload. Select an agent to send prompts to its Service.</p>';

    const setup = '<div class="pf-v6-c-card pf-m-compact pg-setup"><div class="pf-v6-c-card__title">' +
      '<div class="pf-v6-c-card__title-text">Session setup</div>' +
      '<div class="skill-card__meta">Ad hoc — exists only for this playground run</div></div>' +
      '<div class="pf-v6-c-card__body">' +
      '<div class="pg-field"><label class="pf-v6-c-form__label" for="pg-agent"><span class="pf-v6-c-form__label-text">Agent</span></label>' +
      '<span class="pf-v6-c-form-control"><select id="pg-agent" data-action="pg-agent">' +
      agentOptions.map((a) => '<option value="' + esc(a) + '"' + (pg.agent === a ? ' selected' : '') + '>' +
        (a === 'freestyle' ? 'Freestyle (no agent)' : esc(a)) + '</option>').join('') +
      '</select></span></div>' +
      '<div class="pg-field"><label class="pf-v6-c-form__label" for="pg-model"><span class="pf-v6-c-form__label-text">Model</span></label>' +
      '<span class="pf-v6-c-form-control"><select id="pg-model" data-action="pg-model">' +
      MODELS.map((m) => '<option value="' + esc(m) + '"' + (pg.model === m ? ' selected' : '') + '>' + esc(m) + '</option>').join('') +
      '</select></span></div>' +
      '<div class="pg-field"><div class="pg-field__head"><span class="pf-v6-c-form__label-text">Catalog entry</span></div>' +
      templateInfo + '</div>' +
      '<dl class="pf-v6-c-description-list pf-m-compact">' +
      osDl('Sandbox', 'OpenShell · deny-all egress') +
      osDl('Routing', 'API → Service → pod') +
      osDl('Idle offload', 'after 15m · wakes on prompt') +
      '</dl>' +
      '<div class="pg-setup-actions">' +
      '<button class="pf-v6-c-button pf-m-secondary pf-m-small" type="button" data-action="pg-clear">' +
      '<span class="pf-v6-c-button__text">Clear transcript</span></button>' +
      '<button class="pf-v6-c-button pf-m-link pf-m-small" type="button" data-action="pg-reset">' +
      '<span class="pf-v6-c-button__text">Reset session</span></button></div>' +
      '</div></div>';

    return '<div class="console-mb-md"><h2 class="console-page-title" style="font-size:1.15rem">Agent playground</h2>' +
      '<p class="muted" style="margin:.25rem 0 0;font-size:.875rem">' +
      'Select an agent and the console calls its Service through the API. The reply is produced by the pod.</p></div>' +
      '<div class="playground-layout">' + chat + setup + '</div>';
  }

  /* --------------------------------------------------------- open shell --- */

  function osDl(term, value) {
    return '<div class="pf-v6-c-description-list__group">' +
      '<dt class="pf-v6-c-description-list__term"><span class="pf-v6-c-description-list__text">' + term + '</span></dt>' +
      '<dd class="pf-v6-c-description-list__description"><div class="pf-v6-c-description-list__text">' + value + '</div></dd></div>';
  }

  function osQuarantined() {
    return quarantinedAgents();
  }

  function osStatCard(label, value, meta, tone) {
    return '<div class="pf-v6-c-card pf-m-compact"><div class="pf-v6-c-card__body">' +
      '<div class="capacity-card__label">' + esc(label) + '</div>' +
      '<div class="capacity-card__value os-stat-value">' +
      (tone === 'ok' ? '<span class="os-dot os-dot--ok"></span>' : tone === 'warn' ? '<span class="os-dot os-dot--warn"></span>' : '') +
      esc(value) + '</div>' +
      '<div class="skill-card__meta">' + esc(meta) + '</div></div></div>';
  }

  function renderOpenShell() {
    if (state.os.tab === 'policy') return osPoliciesPage();
    if (state.os.tab === 'quarantine') return osQuarantinePage();
    return osSandboxesPage();
  }

  function osSandboxesPage() {
    const agents = AGENTS;
    const running = agents.filter((a) => a.phase.key === 'scheduled').length;
    const starting = agents.filter((a) => a.phase.key === 'starting').length;
    const quarantined = osQuarantined().length;

    const cards = '<div class="capacity-grid os-gateway-grid">' +
      osStatCard('Gateway', GATEWAY.reachable ? 'Reachable' : 'Unreachable',
        GATEWAY.name + ' · ' + (GATEWAY.version || 'unknown') + ' · ' + (GATEWAY.address || 'openshell'),
        GATEWAY.reachable ? 'ok' : 'warn') +
      osStatCard('Sandboxes', String(agents.length), running + ' running · ' + starting + ' starting', '') +
      osStatCard('Policies', String(POLICIES.length), 'selectable at agent build', '') +
      osStatCard('Quarantined', String(quarantined), quarantined ? 'blocked by enforcement' : 'none held', quarantined ? 'warn' : 'ok') +
      '</div>';

    const rows = agents.map((a) => '<tr class="pf-v6-c-table__tr">' +
      '<td class="pf-v6-c-table__td"><span class="cell-with-icon">' + avatar('S', 'sandbox') +
      '<a href="#" data-action="os-open" data-name="' + esc(a.name) + '">' + esc(a.name) + '</a></span></td>' +
      '<td class="pf-v6-c-table__td">' + esc(agentPolicyName(a)) +
      ' <span class="muted mono">v' + esc(a.policyRevision || 1) + '</span></td>' +
      '<td class="pf-v6-c-table__td">' + phaseCell(a.phase) + '</td>' +
      '<td class="pf-v6-c-table__td"><span class="mono">' + esc(a.image || '—') + '</span></td>' +
      '<td class="pf-v6-c-table__td">' + egressLabel(agentEgress(a)) + '</td>' +
      '<td class="pf-v6-c-table__td">' + (a.quarantineReason
        ? '<span class="os-note-error">' + esc(a.quarantineReason) + '</span>'
        : '<span class="muted">—</span>') + '</td>' +
      '<td class="pf-v6-c-table__td pf-v6-c-table__action">' +
      '<button class="pf-v6-c-menu-toggle pf-m-plain" type="button" data-action="os-open" data-name="' + esc(a.name) + '" aria-label="Open ' + esc(a.name) + '">' +
      '<span class="pf-v6-c-menu-toggle__icon">' + ic('ellipsis-v') + '</span></button></td>' +
      '</tr>').join('');

    const table = '<table class="pf-v6-c-table pf-m-grid-lg pf-m-compact console-table">' +
      '<thead class="pf-v6-c-table__thead"><tr class="pf-v6-c-table__tr">' +
      '<th class="pf-v6-c-table__th" scope="col">Sandbox</th>' +
      '<th class="pf-v6-c-table__th" scope="col">Policy</th>' +
      '<th class="pf-v6-c-table__th" scope="col">Status</th>' +
      '<th class="pf-v6-c-table__th" scope="col">Image</th>' +
      '<th class="pf-v6-c-table__th" scope="col">Egress</th>' +
      '<th class="pf-v6-c-table__th" scope="col">Quarantine</th>' +
      '<th class="pf-v6-c-table__th pf-v6-c-table__cell-empty" scope="col"><span class="pf-v6-screen-reader">Actions</span></th>' +
      '</tr></thead><tbody class="pf-v6-c-table__tbody">' +
      (rows || '<tr class="pf-v6-c-table__tr"><td class="pf-v6-c-table__td" colspan="7">' +
        '<div class="pf-v6-c-empty-state pf-m-sm"><div class="pf-v6-c-empty-state__content">' +
        '<div class="pf-v6-c-empty-state__header"><div class="pf-v6-c-empty-state__icon">' + ic('ship') + '</div>' +
        '<div class="pf-v6-c-empty-state__title"><h4 class="pf-v6-c-empty-state__title-text">No sandboxes</h4></div></div>' +
        '<div class="pf-v6-c-empty-state__body">A sandbox is created with each agent. Create an agent to see it here.</div>' +
        '<div class="pf-v6-c-empty-state__footer"><div class="pf-v6-c-empty-state__actions">' +
        '<button class="pf-v6-c-button pf-m-primary pf-m-small" type="button" data-action="open-wizard"><span class="pf-v6-c-button__text">Create agent</span></button>' +
        '</div></div></div></div></td></tr>') +
      '</tbody></table>';

    return '<div class="os-page-intro"><h2 class="console-page-title" style="font-size:1.15rem">Sandboxes</h2>' +
      '<p class="muted">Agents run as sandboxes under a selected OpenShell policy. The gateway is deployed in the <span class="mono">openshell</span> namespace.</p></div>' +
      cards + table +
      '<p class="muted console-mt-md" style="font-size:.8125rem">' +
      'The selected policy is enforced in two layers: the Kubernetes NetworkPolicy carries the egress ports and deny-all quarantine, ' +
      'and the workload runs non-root with a read-only root filesystem. Host-level allow-listing is the OpenShell proxy\'s job; ' +
      'the policy YAML is mounted into the pod so the runtime can inspect it.</p>';
  }

  function osPoliciesPage() {
    const intro = '<div class="os-page-intro"><h2 class="console-page-title" style="font-size:1.15rem">Sandbox policies</h2>' +
      '<p class="muted">Deployer-owned OpenShell policy documents. Agents pick one at build time; the controller compiles it into the workload and the NetworkPolicy.</p></div>';

    if (!POLICIES.length) {
      return intro + '<div class="pf-v6-c-empty-state pf-m-sm"><div class="pf-v6-c-empty-state__content">' +
        '<div class="pf-v6-c-empty-state__header"><div class="pf-v6-c-empty-state__icon">' + ic('shield-alt') + '</div>' +
        '<div class="pf-v6-c-empty-state__title"><h4 class="pf-v6-c-empty-state__title-text">No sandbox policies</h4></div></div>' +
        '<div class="pf-v6-c-empty-state__body">Install a SandboxPolicy in the ' + esc(PROJECT) + ' project, then reload the console.</div>' +
        '</div></div>';
    }

    const cards = POLICIES.map((p) => {
      const tags = (p.tags || []).map((t) => labelHtml(t, '', true)).join(' ');
      const endpoints = (p.hosts && p.hosts.length)
        ? p.hosts.map((h) => '<span class="mono os-chip">' + esc(h) + '</span>').join(' ')
        : '<span class="muted">no outbound hosts</span>';
      const ports = (p.egressPorts || []).join(', ') || '—';
      const selected = state.os.policyTarget === p.name;
      return '<div class="pf-v6-c-card pf-m-compact skill-card' + (selected ? ' os-policy-card--selected' : '') + '">' +
        '<div class="pf-v6-c-card__title"><div class="pf-v6-c-card__title-text">' + esc(p.displayName) + '</div>' +
        '<div class="skill-card__meta"><span class="mono">' + esc(p.name) + '</span> · ' + labelHtml('v' + p.revision, 'blue', true) +
        ' · ' + p.agents + ' agent' + (p.agents === 1 ? '' : 's') + '</div></div>' +
        '<div class="pf-v6-c-card__body">' +
        '<div class="skill-card__desc">' + esc(p.description) + '</div>' +
        '<div class="os-policy-facts">' +
        '<div><span class="muted">Egress</span> ' + egressLabel(p.egress || 'deny-all') + ' <span class="mono muted">ports ' + esc(ports) + '</span></div>' +
        '<div><span class="muted">Hosts</span> ' + endpoints + '</div>' +
        '<div><span class="muted">Writable</span> <span class="mono">' + esc((p.writablePaths || []).join(', ') || 'none') + '</span>' +
        ' <span class="muted">· uid</span> <span class="mono">' + esc(p.runAsUser || 'image default') + '</span></div>' +
        (p.valid === false ? '<div class="os-note-error">' + esc(p.validation || 'invalid policy') + '</div>' : '') +
        '</div>' +
        '<div class="drawer-label-group">' + tags + '</div>' +
        '</div>' +
        '<div class="pf-v6-c-card__footer"><div class="os-card-actions">' +
        '<button class="pf-v6-c-button pf-m-secondary pf-m-small" type="button" data-action="os-policy-select" data-value="' + esc(p.name) + '">' +
        '<span class="pf-v6-c-button__icon">' + ic('code') + '</span><span class="pf-v6-c-button__text">View policy YAML</span></button>' +
        '</div></div></div>';
    }).join('');

    const selected = policyByName(state.os.policyTarget) || null;
    const detail = selected
      ? '<div class="pf-v6-c-card console-mt-md"><div class="pf-v6-c-card__title">' +
        '<div class="pf-v6-c-card__title-text">' + esc(selected.displayName) + ' · <span class="mono">' + esc(selected.name) + '</span></div>' +
        '<div class="skill-card__meta">OpenShell policy v' + selected.revision + ' · source of truth for the agent runtime</div></div>' +
        '<div class="pf-v6-c-card__body">' + codeBlock(selected.document) + '</div></div>'
      : '';

    return intro + '<div class="skill-grid">' + cards + '</div>' + detail;
  }

  function osQuarantinePage() {
    const held = osQuarantined();
    const intro = '<div class="os-page-intro"><h2 class="console-page-title" style="font-size:1.15rem">Quarantine</h2>' +
      '<p class="muted">A policy violation (or an operator) moves an agent here. The controller scales its Deployment to zero and applies deny-all ingress and egress. ' +
      'Release restores the workload under the same policy revision.</p></div>';

    if (!held.length) {
      return intro + '<div class="pf-v6-c-empty-state pf-m-sm"><div class="pf-v6-c-empty-state__content">' +
        '<div class="pf-v6-c-empty-state__header"><div class="pf-v6-c-empty-state__icon">' + ic('check-circle') + '</div>' +
        '<div class="pf-v6-c-empty-state__title"><h4 class="pf-v6-c-empty-state__title-text">No quarantined agents</h4></div></div>' +
        '<div class="pf-v6-c-empty-state__body">Runtime supervisors report denied requests to <span class="mono">POST /api/v1/agents/&lt;name&gt;/violations</span>. ' +
        'A report quarantines the agent until an operator releases it.</div>' +
        '</div></div>';
    }

    return intro + held.map((a) => '<div class="pf-v6-c-card pf-m-compact os-quarantine-card">' +
      '<div class="pf-v6-c-card__title"><div class="pf-v6-c-card__title-text">' + esc(a.name) + '</div>' +
      '<div class="skill-card__meta">policy ' + esc(agentPolicyName(a)) + ' v' + esc(a.policyRevision || 1) +
      ' · ' + esc(a.quarantinedAt ? timeAgo(a.quarantinedAt) : 'just now') + '</div></div>' +
      '<div class="pf-v6-c-card__body">' +
      '<div style="font-size:.8125rem;margin-block-end:.4rem">' + esc(a.quarantineReason || 'Policy violation') + '</div>' +
      (a.quarantineDetail ? '<div class="mono os-quarantine-detail">' + esc(a.quarantineDetail) + '</div>' : '') +
      '<div class="muted" style="font-size:.8125rem;margin-block-start:.5rem">Enforced: replicas 0 · NetworkPolicy deny-all · Service retained</div>' +
      '</div>' +
      '<div class="pf-v6-c-card__footer"><div class="os-card-actions">' +
      '<button class="pf-v6-c-button pf-m-primary pf-m-small" type="button" data-action="agent-release" data-name="' + esc(a.name) + '">' +
      '<span class="pf-v6-c-button__text">Release</span></button>' +
      '<button class="pf-v6-c-button pf-m-link pf-m-small" type="button" data-action="agent-open" data-name="' + esc(a.name) + '">' +
      '<span class="pf-v6-c-button__text">Open agent</span></button>' +
      '</div></div></div>').join('');
  }

  function timeAgo(value) {
    const t = Date.parse(value);
    if (isNaN(t)) return 'just now';
    const d = Math.max(0, Date.now() - t);
    if (d < 60000) return 'just now';
    if (d < 3600000) return Math.floor(d / 60000) + 'm ago';
    if (d < 86400000) return Math.floor(d / 3600000) + 'h ago';
    return Math.floor(d / 86400000) + 'd ago';
  }

  /* ------------------------------------------------------------- wizard ---- */

  const WIZARD_STEPS = ['Details', 'Catalog entry', 'Sandbox & policy', 'Review'];

  function wizardModels() {
    const extra = CATALOG.map((c) => c.defaultModel).filter((m) => m && MODELS.indexOf(m) === -1);
    return MODELS.concat(extra);
  }

  function newWizard(templateName) {
    const tpl = catalogByName(templateName) || CATALOG[0] || null;
    const pol = POLICIES[0] || null;
    return {
      step: 1,
      // Defaults come from the catalog entry; the user can change everything
      // except the image, which is owned by the template.
      name: 'ideabot-agent',
      template: tpl ? tpl.name : '',
      policy: pol ? pol.name : '',
      model: tpl && tpl.defaultModel ? tpl.defaultModel : 'gpt-4o-mini',
      sandbox: 'OpenShell',
      isolation: tpl && tpl.defaultIsolation ? tpl.defaultIsolation : 'namespace',
      egress: pol ? (pol.egress || 'deny-all') : 'deny-all',
      ttl: tpl && tpl.defaultTTL ? tpl.defaultTTL : '4h',
      idleOffload: true,
      // Build a per-agent image with the Tekton pipeline by default.
      build: true,
      error: '',
    };
  }

  function wizardCfg(w) {
    return {
      name: w.name || 'ideabot-agent',
      template: w.template,
      policy: w.policy,
      model: w.model,
      sandbox: w.sandbox,
      isolation: w.isolation,
      egress: policyEgress(w.policy),
      ttl: w.ttl,
      idleOffload: w.idleOffload,
      build: w.build !== false,
    };
  }

  function validateAgentName(raw) {
    const name = (raw || '').trim();
    if (!name) return 'Name is required.';
    if (!/^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/.test(name)) {
      return 'Use lowercase letters, numbers and hyphens only (must start and end with a letter or number).';
    }
    if (AGENTS.some((a) => a.name === name)) {
      return 'An agent named "' + name + '" already exists in ' + esc(PROJECT) + '.';
    }
    return '';
  }

  function renderWizard() {
    const w = state.wizard;
    if (!w) {
      $('#overlay-root').innerHTML = '';
      return;
    }

    const nav = WIZARD_STEPS.map((label, idx) => {
      const stepNo = idx + 1;
      const current = w.step === stepNo;
      const done = w.step > stepNo;
      return '<li class="pf-v6-c-wizard__nav-item">' +
        '<button class="pf-v6-c-wizard__nav-link' + (current ? ' pf-m-current' : '') + '" type="button" data-action="wizard-goto" data-value="' + stepNo + '"' +
        (stepNo > w.step ? ' disabled' : '') + '>' +
        '<span class="pf-v6-c-wizard__nav-link-main">' +
        '<span class="pf-v6-c-wizard__nav-link-text">' + esc(label) + '</span>' +
        (done ? '<span class="pf-v6-c-wizard__nav-link-status-icon">' + ic('check-circle') + '</span>' : '') +
        '</span></button></li>';
    }).join('');

    const formGroup = (label, control, helper, required) =>
      '<div class="pf-v6-c-form__group">' +
      '<div class="pf-v6-c-form__group-label"><label class="pf-v6-c-form__label">' +
      '<span class="pf-v6-c-form__label-text">' + label + '</span>' + (required ? '&nbsp;<span class="pf-v6-c-form__label-required">*</span>' : '') +
      '</label></div><div class="pf-v6-c-form__group-control">' + control +
      (helper ? '<div class="pf-v6-c-helper-text"><div class="pf-v6-c-helper-text__item">' +
        '<span class="pf-v6-c-helper-text__item-text">' + helper + '</span></div></div>' : '') +
      '</div></div>';

    const select = (id, value, options, fk) =>
      '<span class="pf-v6-c-form-control"><select id="' + id + '" data-action="wizard-field" data-field="' + fk + '">' +
      options.map((o) => '<option value="' + esc(o) + '"' + (o === value ? ' selected' : '') + '>' + esc(o) + '</option>').join('') +
      '</select></span>';

    let body = '';
    if (w.step === 1) {
      body = '<form class="pf-v6-c-form pf-m-limit-width" novalidate>' +
        formGroup('Agent name',
          '<span class="pf-v6-c-form-control' + (w.error ? ' pf-m-error' : '') + '">' +
          '<input id="wiz-name" type="text" value="' + esc(w.name) + '" data-action="wizard-name"></span>',
          w.error ? '<span style="color:var(--pf-t--global--color--status--danger--default,#f56e6e)">' + esc(w.error) + '</span>'
            : 'Lowercase, unique within the ' + esc(PROJECT) + ' project. The generated manifest uses this as metadata.name.', true) +
        formGroup('Model', select('wiz-model', w.model, wizardModels(), 'model'),
          'Served through the OpenAI-compatible endpoint configured in the project secret.') +
        '</form>';
    } else if (w.step === 2) {
      if (!CATALOG.length) {
        body = '<div class="pf-v6-c-empty-state pf-m-sm"><div class="pf-v6-c-empty-state__content">' +
          '<div class="pf-v6-c-empty-state__title"><h4 class="pf-v6-c-empty-state__title-text">The catalog is empty</h4></div>' +
          '<div class="pf-v6-c-empty-state__body">Install an AgentTemplate in the ' + PROJECT + ' project, then reopen this wizard.</div>' +
          '</div></div>';
      } else {
        const rows = CATALOG.map((c) => {
          const checked = w.template === c.name;
          const used = catalogUsage(c.name);
          return '<div class="wizard-skill-row' + (checked ? ' wizard-skill-row--selected' : '') + '">' +
            '<label class="pf-v6-c-radio"><input class="pf-v6-c-radio__input" type="radio" name="wiz-template" value="' + esc(c.name) + '"' +
            (checked ? ' checked' : '') + ' data-action="wizard-template">' +
            '<span class="pf-v6-c-radio__label"></span></label>' +
            '<div class="wizard-skill-row__text"><span class="wizard-skill-row__title">' + esc(c.displayName) +
            ' <span class="muted">· ' + esc(c.name) + '</span> ' +
            labelHtml(used + ' agent' + (used === 1 ? '' : 's'), '', true) + '</span>' +
            '<small class="muted">' + esc(c.description) + '</small>' +
            '<small class="mono">' + esc(c.image) + '</small></div></div>';
        }).join('');
        body = '<p class="muted" style="margin-block-start:0;font-size:.875rem">' +
          'The catalog entry supplies the image and the description shown in the console. ' +
          'Pick exactly one; the defaults on the next step start from it.</p>' + rows;
      }
    } else if (w.step === 3) {
      const policyRows = POLICIES.length
        ? POLICIES.map((p) => {
          const checked = w.policy === p.name;
          const hosts = (p.hosts || []).length ? p.hosts.join(', ') : 'no outbound hosts';
          return '<div class="wizard-skill-row' + (checked ? ' wizard-skill-row--selected' : '') + '">' +
            '<label class="pf-v6-c-radio"><input class="pf-v6-c-radio__input" type="radio" name="wiz-policy" value="' + esc(p.name) + '"' +
            (checked ? ' checked' : '') + ' data-action="wizard-policy">' +
            '<span class="pf-v6-c-radio__label"></span></label>' +
            '<div class="wizard-skill-row__text"><span class="wizard-skill-row__title">' + esc(p.displayName) +
            ' <span class="muted">· ' + esc(p.name) + '</span> ' + labelHtml('v' + p.revision, 'blue', true) + '</span>' +
            '<small class="muted">' + esc(p.description) + '</small>' +
            '<small class="mono">' + esc(p.egress || 'deny-all') + ' · ' + esc(hosts) + '</small></div></div>';
        }).join('')
        : '<div class="pf-v6-c-empty-state pf-m-sm"><div class="pf-v6-c-empty-state__content">' +
          '<div class="pf-v6-c-empty-state__title"><h4 class="pf-v6-c-empty-state__title-text">No sandbox policies</h4></div>' +
          '<div class="pf-v6-c-empty-state__body">Install a SandboxPolicy in the ' + PROJECT + ' project, then reopen this wizard.</div>' +
          '</div></div>';
      const selectedPolicy = policyByName(w.policy);
      body = '<form class="pf-v6-c-form pf-m-limit-width" novalidate>' +
        '<div class="pf-v6-c-form__group"><div class="pf-v6-c-form__group-label">' +
        '<label class="pf-v6-c-form__label"><span class="pf-v6-c-form__label-text">Session sandbox</span></label></div>' +
        '<div class="pf-v6-c-form__group-control">' +
        '<div class="wizard-sandbox-fixed"><span class="pf-v6-c-label pf-m-blue pf-m-outline"><span class="pf-v6-c-label__content">OpenShell</span></span>' +
        '<span class="muted">Shared-kernel namespace isolation for short-lived, single-tenant sessions.</span></div>' +
        '</div></div>' +
        '<div class="pf-v6-c-form__group"><div class="pf-v6-c-form__group-label">' +
        '<label class="pf-v6-c-form__label"><span class="pf-v6-c-form__label-text">Sandbox policy</span>&nbsp;' +
        '<span class="pf-v6-c-form__label-required">*</span></label></div>' +
        '<div class="pf-v6-c-form__group-control">' + policyRows +
        '<div class="pf-v6-c-helper-text"><div class="pf-v6-c-helper-text__item">' +
        '<span class="pf-v6-c-helper-text__item-text">The policy decides egress and the hardened runtime. ' +
        (selectedPolicy ? 'This agent gets <span class="mono">' + esc(selectedPolicy.egress || 'deny-all') + '</span>.' : 'Select one to continue.') +
        '</span></div></div></div></div>' +
        formGroup('Isolation', select('wiz-isolation', w.isolation, ['microvm', 'namespace'], 'isolation')) +
        formGroup('Session TTL', select('wiz-ttl', w.ttl, ['30m', '1h', '4h', '24h'], 'ttl')) +
        '<div class="pf-v6-c-form__group"><div class="pf-v6-c-form__group-control">' +
        '<label class="pf-v6-c-switch"><input class="pf-v6-c-switch__input" type="checkbox"' + (w.idleOffload ? ' checked' : '') + ' data-action="wizard-idle">' +
        '<span class="pf-v6-c-switch__toggle"></span>' +
        '<span class="pf-v6-c-switch__label">Offload the agent after 15 minutes idle</span></label>' +
        '</div></div>' +
        '<div class="pf-v6-c-form__group"><div class="pf-v6-c-form__group-control">' +
        '<label class="pf-v6-c-switch"><input class="pf-v6-c-switch__input" type="checkbox"' + (w.build !== false ? ' checked' : '') + ' data-action="wizard-build">' +
        '<span class="pf-v6-c-switch__toggle"></span>' +
        '<span class="pf-v6-c-switch__label">Build a per-agent image with Tekton</span></label>' +
        '<div class="pf-v6-c-helper-text"><div class="pf-v6-c-helper-text__item">' +
        '<span class="pf-v6-c-helper-text__item-text">Runs a PipelineRun that builds FROM the catalog image, pushes to the cluster registry, ' +
        'promotes the image to the Agent, then smoke-tests the pod before the agent is marked ready.</span></div></div>' +
        '</div></div></form>';
    } else {
      const cfg = wizardCfg(w);
      const tpl = catalogByName(cfg.template);
      const pol = policyByName(cfg.policy);
      body = '<div class="wizard-summary">' +
        '<div><strong>' + esc(cfg.name) + '</strong> · <span class="mono">' + esc(cfg.model) + '</span></div>' +
        '<div class="muted">Catalog entry: ' + esc(tpl ? tpl.displayName : cfg.template) +
        ' (<span class="mono">' + esc(cfg.template) + '</span>)</div>' +
        '<div class="mono muted">' + esc(tpl ? tpl.image : '—') + '</div>' +
        '<div class="muted">Policy: ' + esc(pol ? pol.displayName : cfg.policy) +
        ' (<span class="mono">' + esc(cfg.policy) + '</span> v' + esc(pol ? pol.revision : 1) + ')' +
        ' · egress ' + esc(cfg.egress) + '</div>' +
        '<div class="muted">' + esc(cfg.sandbox) + ' / ' + esc(cfg.isolation) +
        ' · TTL ' + esc(cfg.ttl) + '</div>' +
        '<div class="muted">Idle offload: ' + (cfg.idleOffload ? 'after 15m' : 'disabled') + '</div>' +
        '<div class="muted">Build: ' + (cfg.build ? 'Tekton pipeline (per-agent image)' : 'use the catalog image directly') + '</div>' +
        '</div>' + codeBlock(manifestYaml(cfg));
    }

    const footer =
      '<footer class="pf-v6-c-wizard__footer"><div class="pf-v6-c-action-list">' +
      '<div class="pf-v6-c-action-list__group">' +
      '<div class="pf-v6-c-action-list__item">' +
      '<button class="pf-v6-c-button pf-m-secondary" type="button" data-action="wizard-back"' + (w.step === 1 ? ' disabled' : '') + '>' +
      '<span class="pf-v6-c-button__text">Back</span></button></div>' +
      '<div class="pf-v6-c-action-list__item">' +
      (w.step === 4
        ? '<button class="pf-v6-c-button pf-m-primary" type="button" data-action="wizard-create"><span class="pf-v6-c-button__text">Create agent</span></button>'
        : '<button class="pf-v6-c-button pf-m-primary" type="button" data-action="wizard-next"><span class="pf-v6-c-button__text">Next</span></button>') +
      '</div></div>' +
      '<div class="pf-v6-c-action-list__group"><div class="pf-v6-c-action-list__item">' +
      '<button class="pf-v6-c-button pf-m-link" type="button" data-action="wizard-cancel"><span class="pf-v6-c-button__text">Cancel</span></button>' +
      '</div></div></div></footer>';

    $('#overlay-root').innerHTML =
      '<div class="console-backdrop" data-action="wizard-backdrop">' +
      '<div class="pf-v6-c-modal-box pf-m-lg console-wizard-modal" role="dialog" aria-modal="true" aria-label="Create agent">' +
      '<div class="pf-v6-c-wizard">' +
      '<div class="pf-v6-c-wizard__header"><div class="pf-v6-c-wizard__close">' +
      '<button class="pf-v6-c-button pf-m-plain" type="button" data-action="wizard-cancel" aria-label="Close">' +
      '<span class="pf-v6-c-button__icon">' + ic('times') + '</span></button></div>' +
      '<div class="pf-v6-c-wizard__title"><h1 class="pf-v6-c-wizard__title-text">Create agent</h1></div>' +
      '<div class="pf-v6-c-wizard__description">Pick a catalog entry and run its image in an OpenShell sandbox.</div>' +
      '</div>' +
      '<div class="pf-v6-c-wizard__outer-wrap"><div class="pf-v6-c-wizard__inner-wrap">' +
      '<nav class="pf-v6-c-wizard__nav" aria-label="Wizard steps"><ol class="pf-v6-c-wizard__nav-list">' + nav + '</ol></nav>' +
      '<main class="pf-v6-c-wizard__main"><div class="pf-v6-c-wizard__main-body">' + body + '</div></main>' +
      '</div></div>' + footer + '</div></div></div>';
  }

  /* --------------------------------------------------------- interaction --- */

  let floating = null;

  function closeFloating() {
    if (floating) {
      floating.remove();
      floating = null;
    }
  }

  function openFloating(anchor, html, width) {
    closeFloating();
    const el = document.createElement('div');
    el.className = 'floating-menu';
    if (width) el.style.width = width;
    el.innerHTML = '<div class="pf-v6-c-menu"><div class="pf-v6-c-menu__content">' +
      '<ul class="pf-v6-c-menu__list">' + html + '</ul></div></div>';
    $('#floating-root').appendChild(el);
    const rect = anchor.getBoundingClientRect();
    const menuRect = el.getBoundingClientRect();
    let left = Math.min(rect.left, window.innerWidth - menuRect.width - 12);
    let top = rect.bottom + 6;
    if (top + menuRect.height > window.innerHeight - 12) top = Math.max(12, rect.top - menuRect.height - 6);
    el.style.left = Math.max(12, left) + 'px';
    el.style.top = top + 'px';
    floating = el;
  }

  function rerenderAgents() {
    const host = $('#agents-results');
    if (!host) {
      renderTabBody();
      return;
    }
    const rows = filteredAgents();
    const total = rows.length;
    const pages = Math.max(1, Math.ceil(total / state.agents.pageSize));
    if (state.agents.page > pages) state.agents.page = pages;
    const start = (state.agents.page - 1) * state.agents.pageSize;
    const visible = rows.slice(start, start + state.agents.pageSize);

    const wasFocused = document.activeElement && document.activeElement.id === 'agent-filter';
    const caret = wasFocused ? document.activeElement.selectionStart : null;
    const value = state.agents.filter;

    const table = buildAgentsTable(visible);
    const drawer = state.selected
      ? drawerWrap(table)
      : table;
    host.innerHTML = drawer + pagination(rows, total);

    if (wasFocused) {
      const input = $('#agent-filter');
      if (input) {
        input.value = value;
        input.focus();
        input.setSelectionRange(caret, caret);
      }
    }

    const phaseToggle = document.querySelector('[data-action="phase-menu"]');
    if (phaseToggle) {
      const phaseName = state.agents.phase === 'all' ? 'All'
        : (PHASES[state.agents.phase] ? PHASES[state.agents.phase].label : state.agents.phase);
      const text = phaseToggle.querySelector('.pf-v6-c-menu-toggle__text');
      if (text) text.textContent = 'Phase: ' + phaseName;
      phaseToggle.classList.toggle('pf-m-expanded', state.agents.phase !== 'all');
    }
  }

  function buildAgentsTable(visible) {
    const header =
      '<thead class="pf-v6-c-table__thead"><tr class="pf-v6-c-table__tr">' +
      sortTh('name', 'Name') + sortTh('sandbox', 'Sandbox') +
      sortTh('phase', 'Phase') + sortTh('runtime', 'State') + sortTh('egress', 'Egress') +
      sortTh('templateName', 'Template') +
      '<th class="pf-v6-c-table__th" scope="col">Policy</th>' +
      '<th class="pf-v6-c-table__th pf-v6-c-table__cell-empty" scope="col"><span class="pf-v6-screen-reader">Actions</span></th>' +
      '</tr></thead>';

    const body = visible.length
      ? '<tbody class="pf-v6-c-table__tbody">' + visible.map((a) => {
        return '<tr class="pf-v6-c-table__tr">' +
          '<td class="pf-v6-c-table__td"><span class="cell-with-icon">' + avatar('I', 'agent') +
          '<a href="#" data-action="agent-open" data-name="' + esc(a.name) + '">' + esc(a.name) + '</a></span></td>' +
          '<td class="pf-v6-c-table__td">' + esc(a.sandbox) + '</td>' +
          '<td class="pf-v6-c-table__td">' + phaseCell(a.phase) + '</td>' +
          '<td class="pf-v6-c-table__td' + (a.runtime === 'hibernated' ? ' muted' : '') + '">' + esc(a.runtime) + '</td>' +
          '<td class="pf-v6-c-table__td">' + egressLabel(agentEgress(a)) + '</td>' +
          '<td class="pf-v6-c-table__td">' + esc(a.templateName || a.template || '—') + '</td>' +
          '<td class="pf-v6-c-table__td">' + esc(agentPolicyName(a)) + '</td>' +
          '<td class="pf-v6-c-table__td pf-v6-c-table__action">' +
          '<button class="pf-v6-c-menu-toggle pf-m-plain" type="button" data-action="agent-menu" data-name="' + esc(a.name) + '" aria-label="Actions for ' + esc(a.name) + '">' +
          '<span class="pf-v6-c-menu-toggle__icon">' + ic('ellipsis-v') + '</span></button></td>' +
          '</tr>';
      }).join('') + '</tbody>'
      : (function () {
        const filtered = state.agents.filter.trim() !== '' || state.agents.phase !== 'all';
        const title = filtered ? 'No agents match' : 'No agents yet';
        const body = filtered
          ? 'Adjust the name filter or phase to see agents in this project.'
          : 'Create an agent to schedule its first pod and expose it as a Service.';
        const action = filtered
          ? '<button class="pf-v6-c-button pf-m-link pf-m-small" type="button" data-action="clear-filters">Clear filters</button>'
          : '<button class="pf-v6-c-button pf-m-primary pf-m-small" type="button" data-action="open-wizard"><span class="pf-v6-c-button__text">Create agent</span></button>';
        return '<tbody class="pf-v6-c-table__tbody"><tr class="pf-v6-c-table__tr"><td class="pf-v6-c-table__td" colspan="8">' +
          '<div class="pf-v6-c-empty-state pf-m-sm"><div class="pf-v6-c-empty-state__content">' +
          '<div class="pf-v6-c-empty-state__header"><div class="pf-v6-c-empty-state__icon">' + ic(filtered ? 'search' : 'robot') + '</div>' +
          '<div class="pf-v6-c-empty-state__title"><h4 class="pf-v6-c-empty-state__title-text">' + title + '</h4></div></div>' +
          '<div class="pf-v6-c-empty-state__body">' + body + '</div>' +
          '<div class="pf-v6-c-empty-state__footer"><div class="pf-v6-c-empty-state__actions">' + action +
          '</div></div></div></div></td></tr></tbody>';
      })();

    return '<table class="pf-v6-c-table pf-m-grid-lg pf-m-compact console-table" id="agents-table">' + header + body + '</table>';
  }

  function goToPage(delta) {
    state.agents.page = Math.max(1, state.agents.page + delta);
    renderTabBody();
  }

  function openOsView(view) {
    state.os.tab = view || 'sandboxes';
    if (state.os.tab === 'policy' && !state.os.policyTarget && POLICIES.length) {
      state.os.policyTarget = POLICIES[0].name;
    }
  }

  function openAgentDrawer(name) {
    if (!agentByName(name)) {
      toast('That agent no longer exists', 'danger');
      return;
    }
    state.selected = name;
    state.tab = 'agents';
    revealNavSection('agents');
    renderNav();
    renderChrome();
    renderTabBody();
  }

  function renderAll() {
    renderMasthead();
    renderNav();
    renderChrome();
    renderTabBody();
    renderWizard();
  }

  function toast(message, kind) {
    let root = document.getElementById('toast-root');
    if (!root) {
      root = document.createElement('div');
      root.id = 'toast-root';
      root.className = 'console-toasts';
      document.body.appendChild(root);
    }
    const el = document.createElement('div');
    el.className = 'pf-v6-c-alert pf-m-' + (kind || 'success') + ' pf-m-inline console-toast';
    const toastIcon = kind === 'danger' ? 'exclamation-circle' : kind === 'warning' ? 'warning-triangle' : 'check-circle';
    el.innerHTML = '<div class="pf-v6-c-alert__icon">' + ic(toastIcon) + '</div>' +
      '<p class="pf-v6-c-alert__title"><span class="pf-v6-screen-reader">Notification:</span>' + esc(message) + '</p>';
    root.appendChild(el);
    setTimeout(() => {
      el.remove();
      if (!root.children.length) root.remove();
    }, 3200);
  }

  function runAction(promiseFn, onDone, onFail) {
    if (state.busy) return;
    state.busy = true;
    promiseFn()
      .then(() => refreshLive())
      .then(() => {
        if (onDone) onDone();
        // The controller needs a moment to project the new status; one quiet
        // poll after it reconciles keeps the quarantine page from looking stuck.
        setTimeout(() => { refreshLive({ quiet: true }).catch(() => {}); }, 1500);
      })
      .catch((err) => {
        const message = String(err && err.message ? err.message : err);
        toast(message, 'danger');
        state.apiError = message;
        renderTabBody();
        if (onFail) onFail(message);
      })
      .finally(() => { state.busy = false; });
  }

  document.addEventListener('click', (event) => {
    const target = event.target.closest('[data-action]');
    const insideMenu = event.target.closest('.floating-menu');

    if (!insideMenu) closeFloating();

    if (!target) return;
    const action = target.getAttribute('data-action');
    const value = target.getAttribute('data-value');
    const name = target.getAttribute('data-name') || value;

    switch (action) {
      case 'tab':
        state.tab = target.getAttribute('data-tab');
        state.selected = null;
        revealNavSection(state.tab);
        renderNav();
        renderChrome();
        renderTabBody();
        break;

      case 'favorite':
        state.favorite = !state.favorite;
        renderChrome();
        break;

      case 'nav-toggle': {
        const key = target.getAttribute('data-key');
        state.navOpen[key] = !state.navOpen[key];
        renderNav();
        break;
      }

      case 'nav-link': {
        event.preventDefault();
        const tab = target.getAttribute('data-tab');
        const phase = target.getAttribute('data-phase');
        const osView = target.getAttribute('data-os');
        if (tab) {
          state.tab = tab;
          revealNavSection(tab);
          if (tab === 'agents') {
            state.agents.phase = phase || 'all';
            state.agents.page = 1;
          }
          if (tab === 'openshell') openOsView(osView || 'sandboxes');
          renderNav();
          renderChrome();
          renderTabBody();
        }
        break;
      }

      case 'sort': {
        const col = target.getAttribute('data-col');
        if (state.agents.sortBy === col) {
          state.agents.sortDir = state.agents.sortDir === 'asc' ? 'desc' : 'asc';
        } else {
          state.agents.sortBy = col;
          state.agents.sortDir = 'asc';
        }
        renderTabBody();
        break;
      }

      case 'agent-open':
        event.preventDefault();
        openAgentDrawer(name);
        break;

      case 'os-open':
        event.preventDefault();
        openAgentDrawer(name);
        break;

      case 'open-quarantine':
        state.tab = 'openshell';
        state.os.tab = 'quarantine';
        revealNavSection('openshell');
        renderNav();
        renderChrome();
        renderTabBody();
        break;

      case 'os-policy-select':
        state.os.policyTarget = value;
        state.os.tab = 'policy';
        renderTabBody();
        break;

      case 'agent-open-policy':
        state.os.policyTarget = (agentByName(name) || {}).policy || (POLICIES[0] || {}).name || null;
        state.tab = 'openshell';
        state.os.tab = 'policy';
        revealNavSection('openshell');
        renderNav();
        renderChrome();
        renderTabBody();
        break;

      case 'agent-quarantine':
        runAction(
          () => API.quarantine(name, 'Quarantined by an operator', 'Manual containment from the console'),
          () => {
            toast('Quarantined ' + name + ' — replicas 0, ingress and egress denied', 'warning');
            logActivity('policy', 'Quarantined ' + name + ' (manual)', 'os-open', name, 'warning');
          },
        );
        break;

      case 'agent-violation':
        runAction(
          () => API.quarantine(name, 'Denied outbound request to api.github.com:443', 'PUT /repos/ideabot/agents/pulls/42/merge'),
          () => {
            toast('Policy violation reported for ' + name + ' — agent quarantined', 'warning');
            logActivity('policy', 'Denied PUT api.github.com:443 for ' + name + ' — quarantined', 'os-open', name, 'warning');
          },
        );
        break;

      case 'agent-release':
        runAction(
          () => API.release(name),
          () => {
            toast('Released ' + name + ' — workload restored under the same policy');
            logActivity('policy', 'Released ' + name + ' from quarantine', 'os-open', name, 'ok');
          },
        );
        break;

      case 'drawer-close':
        state.selected = null;
        renderTabBody();
        break;

      case 'agent-menu': {
        event.stopPropagation();
        const agent = agentByName(name);
        if (!agent) break;
        const hibernated = agent.runtime === 'hibernated';
        const quarantined = agent.phase.key === 'quarantined';
        openFloating(target, [
          quarantined
            ? menuItem('Release from quarantine', 'agent-release', name, { icon: 'play' })
            : menuItem(hibernated ? 'Resume agent' : 'Hibernate now', hibernated ? 'agent-resume' : 'agent-hibernate', name, { icon: hibernated ? 'play' : 'asleep' }),
          quarantined
            ? menuItem('Report violation (demo)', 'agent-violation', name, { icon: 'warning-triangle' })
            : menuItem('Quarantine agent', 'agent-quarantine', name, { icon: 'warning-triangle' }),
          menuItem('Open policy', 'agent-open-policy', name, { icon: 'shield-alt' }),
          menuItem('Restart sandbox', 'agent-restart', name, { icon: 'sync-alt', disabled: quarantined }),
          menuItem('Open manifest', 'agent-manifest', name, { icon: 'code' }),
          menuItem('Delete agent', 'agent-delete', name, { icon: 'trash' }),
        ].join(''));
        break;
      }

      case 'agent-hibernate':
        runAction(() => API.action(name, 'hibernate'), () => toast('Hibernated ' + name + ' — workload scaled to zero'));
        break;

      case 'agent-resume':
        state.selected = name;
        runAction(() => API.action(name, 'resume'), () => toast('Resumed ' + name));
        break;

      case 'agent-restart':
        runAction(() => API.action(name, 'restart'), () => toast('Restarting the workload for ' + name));
        break;

      case 'agent-manifest':
        openAgentDrawer(name);
        break;

      case 'agent-delete':
        if (state.selected === name) state.selected = null;
        runAction(() => API.deleteAgent(name), () => toast('Deleted ' + name, 'danger'));
        break;

      case 'phase-menu': {
        event.stopPropagation();
        const options = [['All phases', 'all'], ['Scheduled', 'scheduled'], ['Offloaded (idle)', 'offloaded'], ['Sandbox starting', 'starting'], ['Quarantined', 'quarantined']];
        openFloating(target, options.map((o) => menuItem(o[0], 'phase-filter', o[1], { checked: state.agents.phase === o[1] })).join(''));
        break;
      }

      case 'phase-filter':
        state.agents.phase = value;
        state.agents.page = 1;
        renderNav();
        renderTabBody();
        break;

      case 'filter-key-menu':
        event.stopPropagation();
        openFloating(target, menuItem('Name', 'noop', '', { checked: true }) + menuItem('Sandbox', 'noop', '', {}));
        break;

      case 'clear-filters':
        state.agents.filter = '';
        state.agents.phase = 'all';
        state.agents.page = 1;
        renderNav();
        renderTabBody();
        break;

      case 'page-prev': goToPage(-1); break;
      case 'page-next': goToPage(1); break;
      case 'page-first':
        state.agents.page = 1;
        renderTabBody();
        break;
      case 'page-last': {
        const total = filteredAgents().length;
        state.agents.page = Math.max(1, Math.ceil(total / state.agents.pageSize));
        renderTabBody();
        break;
      }

      case 'page-size-menu': {
        event.stopPropagation();
        const sizes = [10, 19, 25, 50];
        openFloating(target, sizes.map((n) => menuItem(n + ' per page', 'page-size', String(n), { checked: state.agents.pageSize === n })).join(''));
        break;
      }

      case 'page-size':
        state.agents.pageSize = parseInt(value, 10);
        state.agents.page = 1;
        renderTabBody();
        break;

      case 'pg-send':
        sendPlayground();
        break;

      case 'pg-example':
        state.playground.draft = value || '';
        renderTabBody();
        {
          const input = $('#pg-input');
          if (input) {
            input.focus();
            input.setSelectionRange(input.value.length, input.value.length);
          }
        }
        break;

      case 'pg-clear':
        state.playground.messages = [];
        state.playground.pending = false;
        state.playground.draft = '';
        state.playground.run = (state.playground.run || 0) + 1;
        renderTabBody();
        break;

      case 'pg-reset':
        state.playground = newPlayground();
        renderTabBody();
        break;

      case 'copy-yaml': {
        const code = document.querySelector('.pf-v6-c-code-block__code');
        if (code && navigator.clipboard) {
          navigator.clipboard.writeText(code.textContent).then(() => toast('Manifest copied to clipboard')).catch(() => {});
        }
        break;
      }

      case 'open-wizard':
        if (!CATALOG.length) {
          toast('The agent catalog is empty — install an AgentTemplate first', 'danger');
          break;
        }
        if (!POLICIES.length) {
          toast('No sandbox policies are installed — install a SandboxPolicy first', 'danger');
          break;
        }
        state.wizard = newWizard();
        renderWizard();
        break;

      case 'catalog-create': {
        const templateName = target.getAttribute('data-template');
        if (!CATALOG.length) break;
        state.wizard = newWizard(templateName);
        state.wizard.step = 1;
        renderWizard();
        break;
      }

      case 'wizard-cancel':
      case 'wizard-backdrop':
        if (action === 'wizard-backdrop' && event.target !== target) break;
        state.wizard = null;
        renderWizard();
        break;

      case 'wizard-goto':
        state.wizard.step = parseInt(value, 10);
        state.wizard.error = '';
        renderWizard();
        break;

      case 'wizard-next': {
        const w = state.wizard;
        if (w.step === 1) {
          const error = validateAgentName(w.name);
          if (error) {
            w.error = error;
            renderWizard();
            break;
          }
          w.name = w.name.trim();
        }
        if (w.step === 2 && !w.template) {
          toast('Select a catalog entry to run', 'danger');
          break;
        }
        if (w.step === 3 && !w.policy) {
          toast('Select a sandbox policy', 'danger');
          break;
        }
        w.error = '';
        w.step = Math.min(4, w.step + 1);
        renderWizard();
        break;
      }

      case 'wizard-create': {
        const w = state.wizard;
        const error = validateAgentName(w.name);
        if (error) {
          w.error = error;
          w.step = 1;
          renderWizard();
          break;
        }
        if (state.busy) break;
        if (!CATALOG.some((c) => c.name === w.template)) {
          toast('The selected catalog entry no longer exists', 'danger');
          w.step = 2;
          renderWizard();
          break;
        }
        if (!POLICIES.some((p) => p.name === w.policy)) {
          toast('The selected sandbox policy no longer exists', 'danger');
          w.step = 3;
          renderWizard();
          break;
        }
        state.busy = true;
        const cfg = wizardCfg(w);
        const payload = {
          name: cfg.name.trim(),
          template: cfg.template,
          policy: cfg.policy,
          model: cfg.model,
          sandbox: cfg.sandbox,
          isolation: cfg.isolation,
          egress: cfg.egress,
          ttl: cfg.ttl,
          idleOffload: cfg.idleOffload,
          build: cfg.build,
        };
        API.createAgent(payload)
          .then(() => refreshLive())
          .then(() => {
            state.wizard = null;
            state.tab = 'agents';
            state.agents.filter = '';
            state.agents.phase = 'all';
            state.agents.page = 1;
            state.selected = payload.name;
            renderAll();
            toast(payload.build
              ? 'Created ' + payload.name + ' — building the agent image'
              : 'Created ' + payload.name + ' — scheduling workload');
          })
          .catch((err) => {
            const message = String(err && err.message ? err.message : err);
            w.error = message;
            w.step = 1;
            renderWizard();
            toast(message, 'danger');
          })
          .finally(() => { state.busy = false; });
        break;
      }

      case 'api-retry':
        refreshLive();
        break;

      case 'project-menu': {
        const openMenu = () => {
          const namespaces = state.session.namespaces && state.session.namespaces.length
            ? state.session.namespaces : [PROJECT];
          openFloating(target, namespaces.map((ns) => menuItem(esc(ns), 'switch-namespace', ns, {
            checked: ns === PROJECT,
          })).join(''), '260px');
        };
        // Refresh the grant list when the menu opens so an invite accepted in
        // another tab appears without a page reload.
        refreshSession().then(openMenu).catch(openMenu);
        break;
      }

      case 'switch-namespace':
        if (!value || value === PROJECT) break;
        state.activeNamespace = value;
        state.session.namespace = value;
        PROJECT = value;
        state.agents.page = 1;
        state.agents.phase = 'all';
        state.agents.filter = '';
        closeFloating();
        refreshLive();
        toast('Switched to ' + value);
        break;

      case 'access-grant': {
        const input = document.getElementById('access-username');
        const username = input ? input.value.trim() : '';
        if (!username) {
          toast('Enter a GitHub username', 'warning');
          break;
        }
        runAction(() => API.grantAccess(username), () => {
          if (input) input.value = '';
          toast('Granted ' + username + ' access to ' + PROJECT);
        });
        break;
      }

      case 'access-revoke':
        if (!name) break;
        runAction(() => API.revokeAccess(name), () => toast('Removed ' + name + ' from ' + PROJECT));
        break;

      case 'sign-out': {
        const path = state.session.signOutPath || '/oauth2/sign_out';
        window.location.assign(path + (path.indexOf('?') === -1 ? '?' : '&') + 'rd=/');
        break;
      }

      case 'noop':
      default:
        break;
    }
  });

  document.addEventListener('input', (event) => {
    const el = event.target;
    if (el.id === 'agent-filter') {
      state.agents.filter = el.value;
      state.agents.page = 1;
      rerenderAgents();
    }
    if (el.id === 'wiz-name' && state.wizard) {
      state.wizard.name = el.value;
      state.wizard.error = '';
    }
    if (el.id === 'catalog-filter') {
      state.catalogFilter = el.value;
      rerenderCatalog();
    }
    if (el.id === 'pg-input') {
      state.playground.draft = el.value;
    }
  });

  document.addEventListener('change', (event) => {
    const el = event.target;
    const action = el.getAttribute('data-action');

    if (el.matches('[data-action="page-input"]')) {
      const page = Math.max(1, parseInt(el.value, 10) || 1);
      state.agents.page = page;
      renderTabBody();
      return;
    }

    if (action === 'pg-agent') {
      state.playground.agent = el.value;
      if (el.value !== 'freestyle') {
        const agent = AGENTS.find((a) => a.name === el.value);
        if (agent) state.playground.model = agent.model;
      }
      renderTabBody();
      scrollPgTranscript();
      return;
    }

    if (action === 'pg-model') {
      state.playground.model = el.value;
      renderTabBody();
      scrollPgTranscript();
      return;
    }

    if (!state.wizard) return;

    if (action === 'wizard-field') {
      state.wizard[el.getAttribute('data-field')] = el.value;
      if (state.wizard.step === 4) renderWizard();
    }
    if (action === 'wizard-template') {
      const tpl = catalogByName(el.value);
      state.wizard.template = el.value;
      if (tpl) {
        if (tpl.defaultModel) state.wizard.model = tpl.defaultModel;
        if (tpl.defaultIsolation) state.wizard.isolation = tpl.defaultIsolation;
        if (tpl.defaultTTL) state.wizard.ttl = tpl.defaultTTL;
      }
      renderWizard();
    }
    if (action === 'wizard-policy') {
      state.wizard.policy = el.value;
      state.wizard.egress = policyEgress(el.value);
      renderWizard();
    }
    if (action === 'wizard-idle') {
      state.wizard.idleOffload = el.checked;
    }
    if (action === 'wizard-build') {
      state.wizard.build = el.checked;
      if (state.wizard.step === 4) renderWizard();
    }
  });

  document.addEventListener('keydown', (event) => {
    if (event.target && event.target.id === 'access-username' && event.key === 'Enter') {
      event.preventDefault();
      const grant = document.querySelector('[data-action="access-grant"]');
      if (grant) grant.click();
      return;
    }
    if (event.target && event.target.id === 'pg-input' && event.key === 'Enter' && !event.shiftKey) {
      event.preventDefault();
      sendPlayground();
      return;
    }
    if (event.key !== 'Escape') return;
    if (floating) {
      closeFloating();
      return;
    }
    if (state.wizard) {
      state.wizard = null;
      renderWizard();
      return;
    }
    if (state.selected) {
      state.selected = null;
      renderTabBody();
    }
  });

  $('#nav-toggle').addEventListener('click', (event) => {
    const sidebar = $('#sidebar');
    const collapsed = sidebar.classList.toggle('pf-m-collapsed');
    event.currentTarget.setAttribute('aria-expanded', String(!collapsed));
  });

  window.addEventListener('resize', closeFloating);
  window.addEventListener('scroll', closeFloating, true);

  async function bootstrap() {
    try {
      await refreshSession();
    } catch (err) {
      // The OAuth proxy normally redirects before the console loads; a 401
      // here means the API is exposed without identity headers.
      state.apiError = String(err && err.message ? err.message : err);
    }
    await refreshLive();
  }

  bootstrap();
  window.setInterval(() => refreshLive({ quiet: true }), 5000);
})();
