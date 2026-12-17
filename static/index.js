'use strict';

const apiURL = window.location.origin + '/api/';
const siteTitle = 'Schnitzel Gallery';

// File and folder names, and the URL hash, are untrusted: anyone who can
// add a file to the gallery picks its name, and anyone can send a link
// with a crafted hash. So they only ever go into textContent and
// attributes, never into HTML.

function currentDir() {
  return window.location.hash.slice(1);
}

function decode(s) {
  try {
    return decodeURIComponent(s);
  } catch (e) {
    return s; // malformed escape such as "%E0"; show it as typed
  }
}

// The breadcrumbs, page heading and tab title follow the hash, so they
// are right while a folder loads and if it fails to.
function showLocation() {
  const chunks = currentDir().split('/').filter((chunk) => chunk !== '');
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
  document.title = chunks.length ? here + ' – ' + siteTitle : siteTitle;
}

function showStatus(text) {
  const status = document.querySelector('.status');
  status.textContent = text;
  status.hidden = !text;
}

function card(href, item, newTab) {
  const link = document.createElement('a');
  link.className = 'card';
  link.setAttribute('href', href);
  link.setAttribute('title', item.name);
  if (newTab) {
    link.setAttribute('target', '_blank');
  }

  const img = document.createElement('img');
  // Only fetch thumbnails as they scroll into view; set before src.
  img.setAttribute('loading', 'lazy');
  img.setAttribute('decoding', 'async');
  img.setAttribute('alt', '');
  img.setAttribute('src', item.thumbnail);

  const name = document.createElement('span');
  name.textContent = item.name;
  const title = document.createElement('span');
  title.className = 'card-title';
  title.append(name);

  link.append(img, title);
  const li = document.createElement('li');
  li.append(link);
  return li;
}

// Each navigation bumps this, so a slow response for a folder the user
// has already left can't overwrite the one they are looking at now.
let currentRequest = 0;

async function getFiles(dir) {
  const request = ++currentRequest;
  const isCurrent = () => request === currentRequest;

  showLocation();
  document.querySelector('.cards').replaceChildren();
  showStatus('');
  // Only say "Loading…" if it takes long enough to notice.
  const loading = setTimeout(() => isCurrent() && showStatus('Loading…'), 300);

  let items;
  try {
    const resp = await fetch(apiURL + dir);
    if (!resp.ok) {
      if (isCurrent()) {
        showStatus(resp.status === 404
          ? 'This folder doesn’t exist.'
          : 'Couldn’t load this folder (error ' + resp.status + ').');
      }
      return;
    }
    items = await resp.json();
  } catch (err) {
    console.error('failed to load ' + dir, err);
    if (isCurrent()) {
      showStatus('Couldn’t load this folder. Check your connection and try again.');
    }
    return;
  } finally {
    clearTimeout(loading);
  }
  if (!isCurrent()) {
    return;
  }

  if (items.length === 0) {
    showStatus('This folder is empty.');
    return;
  }
  showStatus('');
  const dirs = items.filter((item) => item.dir);
  const files = items.filter((item) => !item.dir);
  document.querySelector('.cards').append(
    ...dirs.map((item) => card('#' + item.path, item, false)),
    ...files.map((item) => card(item.path, item, true)),
  );
}

getFiles(currentDir());
window.addEventListener('hashchange', () => getFiles(currentDir()));
