const THEME_KEY = 'sub2socks5:theme';
const THEME_ORDER = ['auto', 'light', 'dark'];

const THEME_ICONS = {
  auto: `<svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
    <rect x="2" y="3" width="20" height="14" rx="2" ry="2"></rect>
    <line x1="8" y1="21" x2="16" y2="21"></line>
    <line x1="12" y1="17" x2="12" y2="21"></line>
  </svg>`,
  light: `<svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
    <circle cx="12" cy="12" r="4"></circle>
    <line x1="12" y1="2" x2="12" y2="5"></line>
    <line x1="12" y1="19" x2="12" y2="22"></line>
    <line x1="4.93" y1="4.93" x2="7.05" y2="7.05"></line>
    <line x1="16.95" y1="16.95" x2="19.07" y2="19.07"></line>
    <line x1="2" y1="12" x2="5" y2="12"></line>
    <line x1="19" y1="12" x2="22" y2="12"></line>
    <line x1="4.93" y1="19.07" x2="7.05" y2="16.95"></line>
    <line x1="16.95" y1="7.05" x2="19.07" y2="4.93"></line>
  </svg>`,
  dark: `<svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
    <path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"></path>
  </svg>`
};

const THEME_LABELS = {
  auto: '主题：跟随系统（点击切换为浅色）',
  light: '主题：浅色模式（点击切换为深色）',
  dark: '主题：深色模式（点击切换为跟随系统）'
};

function getStoredTheme() {
  const saved = localStorage.getItem(THEME_KEY);
  return THEME_ORDER.includes(saved) ? saved : 'auto';
}

function getEffectiveTheme(mode) {
  if (mode === 'light' || mode === 'dark') return mode;
  return window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
}

function applyTheme(mode) {
  const normalized = THEME_ORDER.includes(mode) ? mode : 'auto';
  const effective = getEffectiveTheme(normalized);
  document.documentElement.setAttribute('data-theme', normalized);
  document.documentElement.setAttribute('data-theme-resolved', effective);
  const metaTheme = document.querySelector('meta[name="theme-color"]');
  if (metaTheme) {
    metaTheme.setAttribute('content', effective === 'dark' ? '#0b1120' : '#f0f2f5');
  }
  const btn = document.getElementById('theme-toggle-btn');
  if (btn) {
    btn.innerHTML = THEME_ICONS[normalized];
    btn.setAttribute('title', THEME_LABELS[normalized]);
    btn.setAttribute('aria-label', THEME_LABELS[normalized]);
    btn.dataset.themeMode = normalized;
  }
}

function ensureThemeToggleButton() {
  let btn = document.getElementById('theme-toggle-btn');
  if (!btn) {
    btn = document.createElement('button');
    btn.id = 'theme-toggle-btn';
    btn.type = 'button';
    btn.className = 'theme-toggle-btn';
    document.body.appendChild(btn);
  }
  if (!btn.dataset.bound) {
    btn.dataset.bound = '1';
    btn.addEventListener('click', () => {
      const current = getStoredTheme();
      const next = THEME_ORDER[(THEME_ORDER.indexOf(current) + 1) % THEME_ORDER.length];
      localStorage.setItem(THEME_KEY, next);
      applyTheme(next);
    });
  }
  applyTheme(getStoredTheme());
}

applyTheme(getStoredTheme());
if (document.readyState === 'loading') {
  document.addEventListener('DOMContentLoaded', ensureThemeToggleButton);
} else {
  ensureThemeToggleButton();
}

if (window.matchMedia) {
  window.matchMedia('(prefers-color-scheme: dark)').addEventListener('change', () => {
    if (getStoredTheme() === 'auto') {
      applyTheme('auto');
    }
  });
}

window.addEventListener('storage', (event) => {
  if (event.key === THEME_KEY) {
    applyTheme(getStoredTheme());
  }
});

export function showUnsavedConfirmModal(message) {
  return new Promise((resolve) => {
    const existing = document.getElementById('unsaved-confirm-overlay');
    if (existing) existing.remove();

    const overlay = document.createElement('div');
    overlay.id = 'unsaved-confirm-overlay';
    overlay.className = 'overlay';
    overlay.setAttribute('role', 'dialog');
    overlay.setAttribute('aria-modal', 'true');

    const card = document.createElement('div');
    card.className = 'overlay-card';
    card.style.maxWidth = '420px';

    const title = document.createElement('h3');
    title.textContent = '有未保存的修改';
    title.style.marginTop = '0';

    const desc = document.createElement('div');
    desc.className = 'overlay-detail';
    desc.textContent = message || '当前修改尚未保存，确定放弃修改并离开吗？';
    desc.style.marginBottom = '18px';

    const actions = document.createElement('div');
    actions.className = 'overlay-actions';
    actions.style.gap = '10px';

    const stayBtn = document.createElement('button');
    stayBtn.type = 'button';
    stayBtn.textContent = '继续编辑';

    const leaveBtn = document.createElement('button');
    leaveBtn.type = 'button';
    leaveBtn.className = 'danger-button';
    leaveBtn.textContent = '放弃并离开';

    const close = (result) => {
      document.removeEventListener('keydown', onKeyDown);
      overlay.remove();
      resolve(result);
    };

    const onKeyDown = (event) => {
      if (event.key === 'Escape') close(false);
    };

    stayBtn.addEventListener('click', () => close(false));
    leaveBtn.addEventListener('click', () => close(true));
    overlay.addEventListener('click', (event) => {
      if (event.target === overlay) close(false);
    });
    document.addEventListener('keydown', onKeyDown);

    actions.appendChild(stayBtn);
    actions.appendChild(leaveBtn);
    card.appendChild(title);
    card.appendChild(desc);
    card.appendChild(actions);
    overlay.appendChild(card);
    document.body.appendChild(overlay);
    stayBtn.focus();
  });
}
