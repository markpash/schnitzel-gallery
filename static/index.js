'use strict';

const apiURL = window.location.origin + '/api/';
const siteTitle = 'Schnitzel Gallery';

// File and folder names, and the URL hash, are untrusted: anyone who can
// add a file to the gallery picks its name, and anyone can send a link
// with a crafted hash. So they only ever go into textContent and
// attributes, never into HTML.

// Files the viewer shows. Anything else opens in a new tab.
const imageTypes = new Set(['jpg', 'jpeg', 'jfif', 'png', 'apng', 'gif', 'webp', 'avif', 'bmp', 'svg']);
const videoTypes = new Set(['mp4', 'm4v', 'webm', 'ogv', 'mov']);
// Images the server can make thumbnails of, so the viewer can show the
// thumbnail while the original loads.
const thumbnailTypes = new Set(['jpg', 'jpeg', 'jfif', 'png', 'gif', 'webp', 'bmp']);

function extension(name) {
  const dot = name.lastIndexOf('.');
  return dot > 0 ? name.slice(dot + 1).toLowerCase() : '';
}

function kind(item) {
  if (item.dir) {
    return 'folder';
  }
  const ext = extension(item.name);
  if (imageTypes.has(ext)) {
    return 'image';
  }
  return videoTypes.has(ext) ? 'video' : 'other';
}

// Natural order: "photo2" before "photo10", and case doesn't matter.
// Names that still tie, such as "a.jpg" and "A.jpg", fall back to plain
// comparison so the order is always the same.
const collator = new Intl.Collator(undefined, { numeric: true, sensitivity: 'base' });
function byName(a, b) {
  return collator.compare(a.name, b.name) || (a.name < b.name ? -1 : a.name > b.name ? 1 : 0);
}

function decode(s) {
  try {
    return decodeURIComponent(s);
  } catch (e) {
    return s; // malformed escape such as "%E0"; show it as typed
  }
}

// The hash is "#<folder>", or "#<folder>?view=<file name>" while the
// viewer is open. The API escapes each segment of a folder path, so a
// literal "?" can't be part of one.
function parseHash() {
  const hash = window.location.hash.slice(1);
  const q = hash.indexOf('?');
  const dir = (q === -1 ? hash : hash.slice(0, q)).split('/').filter((s) => s !== '').join('/');
  const view = q === -1 ? null : new URLSearchParams(hash.slice(q + 1)).get('view');
  return { dir, view };
}

function hashFor(dir, view) {
  return '#' + dir + (view === null ? '' : '?' + new URLSearchParams({ view }));
}

const svgNS = 'http://www.w3.org/2000/svg';
const icons = {
  folder: 'M2 6a2 2 0 0 1 2-2h5l2 2h9a2 2 0 0 1 2 2v10a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2z',
  play: 'M7 4.5v15l12.5-7.5z',
};

function icon(name) {
  const svg = document.createElementNS(svgNS, 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('aria-hidden', 'true');
  const shape = document.createElementNS(svgNS, 'path');
  shape.setAttribute('d', icons[name]);
  svg.append(shape);
  return svg;
}

// --- Location, title and status ----------------------------------------

let folderTitle = siteTitle;

// The breadcrumbs, page heading and tab title follow the hash, so they
// are right while a folder loads and if it fails to.
function showLocation(dir) {
  const chunks = dir === '' ? [] : dir.split('/');
  const crumbs = [{ uri: '#', name: 'Home' }];
  chunks.forEach((chunk, i) => {
    crumbs.push({ uri: '#' + chunks.slice(0, i + 1).join('/'), name: decode(chunk) });
  });

  const parts = [];
  crumbs.forEach((crumb, i) => {
    if (i > 0) {
      const separator = document.createElement('span');
      separator.className = 'separator';
      separator.setAttribute('aria-hidden', 'true');
      separator.textContent = '/';
      parts.push(separator);
    }
    const link = document.createElement('a');
    link.setAttribute('href', crumb.uri);
    link.textContent = crumb.name;
    if (i === crumbs.length - 1) {
      link.setAttribute('aria-current', 'page');
    }
    parts.push(link);
  });
  document.querySelector('.breadcrumb').replaceChildren(...parts);

  const here = crumbs[crumbs.length - 1].name;
  document.querySelector('h1').textContent = here;
  folderTitle = chunks.length ? here + ' – ' + siteTitle : siteTitle;
  document.title = folderTitle;
}

function showStatus(element, text) {
  element.textContent = text;
  element.hidden = !text;
}

// --- Folder listing ----------------------------------------------------

let shownDir = null; // the folder on screen, or loading
let folderLoad = Promise.resolve();
let viewable = []; // its images and videos, in display order
const cardLinks = new Map(); // item -> its card's link

function card(item) {
  const type = kind(item);
  const link = document.createElement('a');
  link.className = 'card';
  link.setAttribute('title', item.name);
  if (type === 'folder') {
    link.setAttribute('href', '#' + item.path);
  } else {
    // Images and videos open in the viewer, but keep a real link so
    // middle-click, Ctrl-click and "Open in new tab" still work.
    link.setAttribute('href', item.path);
    link.setAttribute('target', '_blank');
    if (type === 'image' || type === 'video') {
      link.addEventListener('click', (e) => {
        if (e.button !== 0 || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) {
          return;
        }
        e.preventDefault();
        openViewer(item);
      });
    }
  }

  const img = document.createElement('img');
  // Only fetch thumbnails as they scroll into view; set before src.
  img.setAttribute('loading', 'lazy');
  img.setAttribute('decoding', 'async');
  img.setAttribute('alt', '');
  img.setAttribute('src', item.thumbnail);
  link.append(img);

  // Folders, videos and files the viewer can't show get a label, so
  // they don't look like photos.
  if (type !== 'image') {
    const badge = document.createElement('span');
    badge.className = 'badge';
    if (type === 'other') {
      badge.textContent = extension(item.name).toUpperCase() || 'File';
    } else {
      const label = document.createElement('span');
      label.className = 'visually-hidden';
      label.textContent = type === 'folder' ? 'Folder' : 'Video';
      badge.append(icon(type === 'folder' ? 'folder' : 'play'), label);
    }
    link.append(badge);
  }

  const name = document.createElement('span');
  name.textContent = item.name;
  const title = document.createElement('span');
  title.className = 'card-title';
  title.append(name);
  link.append(title);

  cardLinks.set(item, link);
  const li = document.createElement('li');
  li.append(link);
  return li;
}

// Each navigation bumps this, so a slow response for a folder the user
// has already left can't overwrite the one they are looking at now.
let currentRequest = 0;

async function showFolder(dir) {
  const request = ++currentRequest;
  const isCurrent = () => request === currentRequest;
  const cards = document.querySelector('.cards');
  const status = document.querySelector('.status');

  shownDir = dir;
  viewable = [];
  cardLinks.clear();
  showLocation(dir);
  cards.replaceChildren();
  showStatus(status, '');
  // Only say "Loading…" if it takes long enough to notice.
  const loading = setTimeout(() => isCurrent() && showStatus(status, 'Loading…'), 300);

  let items;
  try {
    const resp = await fetch(apiURL + dir);
    if (!resp.ok) {
      if (isCurrent()) {
        showStatus(status, resp.status === 404
          ? 'This folder doesn’t exist.'
          : 'Couldn’t load this folder (error ' + resp.status + ').');
      }
      return;
    }
    items = await resp.json();
  } catch (err) {
    console.error('failed to load ' + dir, err);
    if (isCurrent()) {
      showStatus(status, 'Couldn’t load this folder. Check your connection and try again.');
    }
    return;
  } finally {
    clearTimeout(loading);
  }
  if (!isCurrent()) {
    return;
  }

  if (items.length === 0) {
    showStatus(status, 'This folder is empty.');
    return;
  }
  showStatus(status, '');
  const dirs = items.filter((item) => item.dir).sort(byName);
  const files = items.filter((item) => !item.dir).sort(byName);
  viewable = files.filter((item) => kind(item) === 'image' || kind(item) === 'video');
  cards.append(...dirs.map(card), ...files.map(card));
}

// --- Navigation and scroll position ------------------------------------

// The cards are built after the listing loads, too late for the
// browser's own scroll restoration, so each history entry gets a key
// and we remember its scroll position ourselves. Positions are kept for
// the tab's lifetime, so they survive a reload too.
history.scrollRestoration = 'manual';
const positionsKey = 'schnitzel-gallery-scroll';
const positions = (() => {
  try {
    return new Map(JSON.parse(sessionStorage.getItem(positionsKey)) || []);
  } catch (e) {
    return new Map();
  }
})();
let entryKey = null; // the history entry on screen
let lastScrollY = window.scrollY;
window.addEventListener('scroll', () => {
  lastScrollY = window.scrollY;
}, { passive: true });
window.addEventListener('pagehide', () => {
  if (entryKey !== null) {
    positions.set(entryKey, window.scrollY);
  }
  try {
    sessionStorage.setItem(positionsKey, JSON.stringify([...positions].slice(-100)));
  } catch (e) {
    // storage full or disabled; positions just won't survive a reload
  }
});

function newKey() {
  return 'k' + Date.now().toString(36) + Math.random().toString(36).slice(2, 8);
}

async function route() {
  if (entryKey !== null) {
    positions.set(entryKey, lastScrollY);
  }
  let key = history.state && history.state.key;
  if (!key) {
    key = newKey();
    history.replaceState({ ...history.state, key }, '');
  }
  entryKey = key;

  const { dir } = parseHash();
  const changed = dir !== shownDir;
  if (changed) {
    closeViewer(false);
    folderLoad = showFolder(dir);
  }
  await folderLoad;
  if (entryKey !== key) {
    return; // the user has moved on
  }
  if (changed) {
    // Back to a folder seen before: where they were. Anywhere new: the top.
    window.scrollTo(0, positions.get(key) || 0);
  }
  syncViewer(parseHash().view);
}

// --- Viewer ------------------------------------------------------------

const viewer = document.querySelector('.viewer');
const viewerStage = viewer.querySelector('.viewer-stage');
const viewerStatus = viewer.querySelector('.viewer-status');
const viewerPrev = viewer.querySelector('.viewer-prev');
const viewerNext = viewer.querySelector('.viewer-next');
let viewIndex = -1; // position in viewable of the item shown
let viewToken = 0; // bumped for each item shown, to drop late loads
let syncURLOnClose = true;

// Opening the viewer adds a history entry, so Back closes it. Moving
// between items replaces that entry rather than adding more.
function openViewer(item) {
  history.pushState({ key: newKey(), viewer: true }, '', hashFor(shownDir, item.name));
  route();
}

function syncViewer(view) {
  if (view === null) {
    closeViewer(false);
    return;
  }
  const index = viewable.findIndex((item) => item.name === view);
  if (index === -1) {
    // Probably a link to a file that has since gone: show the folder.
    closeViewer(false);
    history.replaceState({ key: entryKey }, '', hashFor(shownDir, null));
    return;
  }
  if (index !== viewIndex) {
    showItem(index);
  }
  if (!viewer.open) {
    viewer.showModal();
  }
}

function closeViewer(syncURL) {
  if (viewer.open) {
    syncURLOnClose = syncURL;
    viewer.close();
  }
}

function clearStage() {
  // Stop a video playing or downloading before removing it.
  for (const video of viewerStage.querySelectorAll('video')) {
    video.pause();
    video.removeAttribute('src');
    video.load();
  }
  viewerStage.replaceChildren();
}

function preload(index) {
  const item = viewable[index];
  if (item && kind(item) === 'image') {
    new Image().src = item.path;
  }
}

function showItem(index) {
  const item = viewable[index];
  const token = ++viewToken;
  const isCurrent = () => token === viewToken;
  viewIndex = index;

  viewer.querySelector('.viewer-count').textContent = (index + 1) + ' / ' + viewable.length;
  viewer.querySelector('.viewer-name').textContent = item.name;
  viewer.querySelector('.viewer-open').setAttribute('href', item.path);
  viewerPrev.setAttribute('aria-disabled', String(index === 0));
  viewerNext.setAttribute('aria-disabled', String(index === viewable.length - 1));
  document.title = item.name + ' – ' + folderTitle;

  clearStage();
  showStatus(viewerStatus, '');
  const loading = setTimeout(() => isCurrent() && showStatus(viewerStatus, 'Loading…'), 300);
  const loaded = () => {
    clearTimeout(loading);
    showStatus(viewerStatus, '');
  };
  const failed = (text) => {
    clearTimeout(loading);
    clearStage();
    showStatus(viewerStatus, text);
  };

  if (kind(item) === 'video') {
    const video = document.createElement('video');
    video.className = 'viewer-media';
    video.controls = true;
    video.autoplay = true;
    video.playsInline = true;
    video.preload = 'metadata';
    video.addEventListener('loadeddata', () => isCurrent() && loaded());
    video.addEventListener('error', () => isCurrent() && failed('Couldn’t play this video here. Use “Open in a new tab” to download it.'));
    video.setAttribute('src', item.path);
    viewerStage.append(video);
    return;
  }

  // Show the thumbnail, which the browser already has, scaled up until
  // the original has loaded and been decoded.
  if (thumbnailTypes.has(extension(item.name))) {
    const preview = document.createElement('img');
    preview.className = 'viewer-media viewer-preview';
    preview.setAttribute('alt', '');
    preview.setAttribute('src', item.thumbnail);
    viewerStage.append(preview);
  }
  const full = document.createElement('img');
  full.className = 'viewer-media';
  full.setAttribute('alt', item.name);
  full.setAttribute('src', item.path);
  full.decode().then(() => {
    if (isCurrent()) {
      loaded();
      viewerStage.replaceChildren(full);
      preload(index + 1);
      preload(index - 1);
    }
  }, () => isCurrent() && failed('Couldn’t show this image here. Use “Open in a new tab” to see the file.'));
}

function step(delta) {
  const index = viewIndex + delta;
  if (!viewer.open || index === viewIndex || index < 0 || index >= viewable.length) {
    return;
  }
  history.replaceState(history.state, '', hashFor(shownDir, viewable[index].name));
  showItem(index);
}

viewer.addEventListener('close', () => {
  const syncURL = syncURLOnClose;
  syncURLOnClose = true;
  const item = viewable[viewIndex];
  viewIndex = -1;
  ++viewToken;
  clearStage();
  document.title = folderTitle;

  // Closed with Esc or a button rather than by Back: drop the viewer
  // from the URL as well.
  if (syncURL && parseHash().view !== null) {
    if (history.state && history.state.viewer) {
      history.back();
    } else {
      history.replaceState({ key: entryKey }, '', hashFor(shownDir, null));
    }
  }

  // Return to the card of the last item viewed, which may be far from
  // the one first opened.
  const link = item && cardLinks.get(item);
  if (link) {
    link.focus({ preventScroll: true });
    link.scrollIntoView({ block: 'nearest' });
  }
});

viewer.querySelector('.viewer-close').addEventListener('click', () => closeViewer(true));
viewerPrev.addEventListener('click', () => step(-1));
viewerNext.addEventListener('click', () => step(1));
// A click on the dark area around the image closes the viewer.
viewerStage.addEventListener('click', (e) => {
  if (e.target === viewerStage) {
    closeViewer(true);
  }
});

document.addEventListener('keydown', (e) => {
  if (!viewer.open || e.defaultPrevented || e.altKey || e.ctrlKey || e.metaKey || e.shiftKey) {
    return;
  }
  if (e.target instanceof HTMLVideoElement) {
    return; // arrow keys seek
  }
  const moves = { ArrowLeft: -1, ArrowRight: 1, Home: -viewIndex, End: viewable.length - 1 - viewIndex };
  if (e.key in moves) {
    e.preventDefault();
    step(moves[e.key]);
  }
});

// Swipe left and right on touch screens, unless zoomed in, where a
// swipe pans instead.
let touchStart = null;
viewerStage.addEventListener('touchstart', (e) => {
  const t = e.touches[0];
  touchStart = e.touches.length === 1 && !(e.target instanceof HTMLVideoElement)
    ? { x: t.clientX, y: t.clientY }
    : null;
}, { passive: true });
viewerStage.addEventListener('touchend', (e) => {
  if (!touchStart || e.touches.length > 0) {
    return;
  }
  const t = e.changedTouches[0];
  const dx = t.clientX - touchStart.x;
  const dy = t.clientY - touchStart.y;
  touchStart = null;
  const zoomed = window.visualViewport && window.visualViewport.scale > 1.01;
  if (!zoomed && Math.abs(dx) > 50 && Math.abs(dx) > 2 * Math.abs(dy)) {
    step(dx < 0 ? 1 : -1);
  }
}, { passive: true });

route();
window.addEventListener('hashchange', route);
