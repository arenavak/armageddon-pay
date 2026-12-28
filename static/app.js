// Small helpers only; every page works without them.
document.addEventListener('submit', e => {
  const q = e.submitter && e.submitter.dataset.ask || e.target.dataset.ask;
  if (q && !confirm(q)) { e.preventDefault(); return; }
  const b = e.submitter; // a second click must not send the form twice
  if (b && e.target.method === 'post') setTimeout(() => { b.disabled = true; }, 0);
});
document.addEventListener('click', e => {
  const c = e.target.closest('[data-copy]');
  if (c) {
    const el = document.querySelector(c.dataset.copy);
    navigator.clipboard.writeText(el.textContent.trim()).then(() => { const t = c.textContent; c.textContent = 'Copied'; setTimeout(() => c.textContent = t, 1500); });
  }
  if (e.target.closest('.menu')) {
    const s = document.querySelector('.side'); s.classList.toggle('open');
    e.target.closest('.menu').setAttribute('aria-expanded', s.classList.contains('open'));
  }
});
window.addEventListener('pageshow', () => document.querySelectorAll('button[disabled]').forEach(b => b.disabled = false));
document.querySelectorAll('.chart').forEach(ch => {
  const tip = ch.querySelector('.tip');
  const show = g => {
    const r = g.querySelector('.hit').getBoundingClientRect(), p = ch.getBoundingClientRect();
    tip.textContent = g.dataset.tip; tip.hidden = false;
    const half = tip.offsetWidth / 2, x = r.left + r.width / 2 - p.left + ch.scrollLeft;
    tip.style.left = Math.max(half, Math.min(ch.scrollWidth - half, x)) + 'px';
    tip.style.top = Math.max(tip.offsetHeight, 60) + 'px';
  };
  ch.querySelectorAll('g.col').forEach(g => {
    g.addEventListener('mouseenter', () => show(g)); g.addEventListener('focus', () => show(g));
    g.addEventListener('mouseleave', () => tip.hidden = true); g.addEventListener('blur', () => tip.hidden = true);
  });
});
