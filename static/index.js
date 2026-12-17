'use strict';

const apiURL = window.location.origin + '/api/';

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

function updateBread() {
  const chunks = currentDir().split('/');
  const crumbs = [{ uri: '#', name: 'Home' }];
  for (let i = 0; i < chunks.length; i++) {
    crumbs.push({ uri: '#' + chunks.slice(0, i + 1).join('/'), name: decode(chunks[i]) });
  }

  document.querySelector('.breadcrumb').replaceChildren(...crumbs.map((crumb) => {
    const link = document.createElement('a');
    link.setAttribute('href', crumb.uri);
    link.style.color = 'whitesmoke';
    link.textContent = '/' + crumb.name;
    return link;
  }));
}

function card(href, item) {
  const link = document.createElement('a');
  link.setAttribute('href', href);

  const img = document.createElement('img');
  img.className = 'article-img';
  img.setAttribute('src', item.thumbnail);
  img.setAttribute('alt', '');

  const title = document.createElement('h1');
  title.className = 'article-title';
  title.textContent = item.name;

  const article = document.createElement('article');
  article.append(img, title);
  link.append(article);
  return link;
}

// Each navigation bumps this, so a slow response for a folder the user
// has already left can't overwrite the one they are looking at now.
let currentRequest = 0;

async function getFiles(dir) {
  const request = ++currentRequest;
  const cards = document.querySelector('.cards');
  cards.replaceChildren();

  let items;
  try {
    const resp = await fetch(apiURL + dir);
    if (!resp.ok) {
      return;
    }
    items = await resp.json();
  } catch (err) {
    console.error('failed to load ' + dir, err);
    return;
  }
  if (request !== currentRequest) {
    return;
  }

  const dirs = items.filter((item) => item.dir);
  const files = items.filter((item) => !item.dir);
  cards.append(
    ...dirs.map((item) => card('#' + item.path, item)),
    ...files.map((item) => {
      const link = card(item.path, item);
      link.setAttribute('target', '_blank');
      return link;
    }),
  );
  updateBread();
}

getFiles(currentDir());
window.addEventListener('hashchange', () => getFiles(currentDir()));
