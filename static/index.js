var apiURL = window.location.origin + '/api/'

// File and folder names, and the URL hash, are untrusted: anyone who can
// add a file to the gallery picks its name, and anyone can send a link
// with a crafted hash. So every element is built with .text() and
// .attr(), never by joining strings of HTML.

function buildLayout() {
  getFiles(window.location.hash.substr(1));
}

function updateBread() {
  var crumbs = [{ uri: '#', name: 'Home' }];
  var chunks = window.location.hash.substr(1).split('/');
  var i;
  for (i = 0; i < chunks.length; i++) {
    var j = 0;
    var uri = '';
    for (j = 0; j < i + 1; j++) {
      uri += '/' + chunks[j];
    }
    var crumb = { uri: '#' + uri.substr(1), name: decodeURIComponent(chunks[i]) };
    crumbs.push(crumb);
  }
  var breadcrumb = $('.breadcrumb').empty();
  for (i = 0; i < crumbs.length; i++) {
    $('<a>')
      .attr('href', crumbs[i].uri)
      .css('color', 'whitesmoke')
      .text('/' + crumbs[i].name)
      .appendTo(breadcrumb);
  }
}

function card(href, item) {
  var link = $('<a>').attr('href', href);
  var article = $('<article>').appendTo(link);
  $('<img>')
    .addClass('article-img')
    .attr({ src: item.thumbnail, alt: '' })
    .appendTo(article);
  $('<h1>').addClass('article-title').text(item.name).appendTo(article);
  return link;
}

function getFiles(dir) {
  $('.cards').empty();
  // jsonp: false stops jQuery turning a "=?" in the URL (which comes
  // from the hash) into a JSONP script load.
  $.ajax({ url: apiURL + dir, dataType: 'json', jsonp: false }).done(function (data) {
    var dirs = [];
    var files = [];
    $.each(data, function (id, item) {
      if (item.dir) {
        dirs.push(item);
      } else {
        files.push(item);
      }
    });
    $.each(dirs, function (id, item) {
      $('.cards').append(card('#' + item.path, item));
    });
    $.each(files, function (id, item) {
      $('.cards').append(card(item.path, item).attr('target', '_blank'));
    });
    updateBread();
  });
}

$(document).ready(function () {
  buildLayout();
  if ('onhashchange' in window) {
    window.onhashchange = function () {
      getFiles(window.location.hash.substr(1));
    }
  }
});
