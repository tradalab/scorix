(function () {
  "use strict";

  function toBytes(s) {
    s = s.replace(/-/g, "+").replace(/_/g, "/");
    while (s.length % 4) s += "=";
    var raw = atob(s), out = new Uint8Array(raw.length);
    for (var i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
    return out.buffer;
  }

  function toText(buf) {
    if (!buf) return null;
    var bytes = new Uint8Array(buf), raw = "";
    for (var i = 0; i < bytes.length; i++) raw += String.fromCharCode(bytes[i]);
    return btoa(raw).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }

  function creationOptions(o) {
    if (window.PublicKeyCredential && PublicKeyCredential.parseCreationOptionsFromJSON) {
      return PublicKeyCredential.parseCreationOptionsFromJSON(o);
    }
    o.challenge = toBytes(o.challenge);
    o.user.id = toBytes(o.user.id);
    (o.excludeCredentials || []).forEach(function (c) { c.id = toBytes(c.id); });
    return o;
  }

  function requestOptions(o) {
    if (window.PublicKeyCredential && PublicKeyCredential.parseRequestOptionsFromJSON) {
      return PublicKeyCredential.parseRequestOptionsFromJSON(o);
    }
    o.challenge = toBytes(o.challenge);
    (o.allowCredentials || []).forEach(function (c) { c.id = toBytes(c.id); });
    return o;
  }

  function credentialJSON(c) {
    if (typeof c.toJSON === "function") return c.toJSON();
    var r = c.response, out = {
      id: c.id,
      rawId: toText(c.rawId),
      type: c.type,
      authenticatorAttachment: c.authenticatorAttachment || undefined,
      clientExtensionResults: c.getClientExtensionResults ? c.getClientExtensionResults() : {},
      response: { clientDataJSON: toText(r.clientDataJSON) }
    };
    if (r.attestationObject) {
      out.response.attestationObject = toText(r.attestationObject);
      if (r.getTransports) out.response.transports = r.getTransports();
    } else {
      out.response.authenticatorData = toText(r.authenticatorData);
      out.response.signature = toText(r.signature);
      out.response.userHandle = toText(r.userHandle);
    }
    return out;
  }

  function post(url, form) {
    return fetch(url, { method: "POST", credentials: "same-origin", body: new URLSearchParams(form) })
      .then(function (res) {
        return res.json().then(function (body) {
          if (!res.ok) throw new Error(body.error || res.statusText);
          return body;
        });
      });
  }

  function passkey(button) {
    var error = document.getElementById("passkey-error");
    var label = document.getElementById("passkey-label");
    var d = button.dataset;
    function show(msg) {
      error.textContent = msg;
      error.hidden = false;
    }
    if (!window.PublicKeyCredential || !navigator.credentials) {
      button.disabled = true;
      show(d.unsupported);
      return;
    }
    button.addEventListener("click", function () {
      error.hidden = true;
      button.disabled = true;
      var base = { csrf: d.csrf, next: d.next };
      post(d.begin, base).then(function (o) {
        if (o.publicKey && o.publicKey.user) {
          return navigator.credentials.create({ publicKey: creationOptions(o.publicKey) });
        }
        return navigator.credentials.get({ publicKey: requestOptions(o.publicKey), mediation: o.mediation || undefined });
      }).then(function (c) {
        var form = { csrf: d.csrf, next: d.next, response: JSON.stringify(credentialJSON(c)) };
        if (label) form.label = label.value;
        return post(d.finish, form);
      }).then(function (body) {
        location.assign(body.next || "/");
      }).catch(function (e) {
        button.disabled = false;
        show(e && e.name === "NotAllowedError" ? d.cancelled : (e && e.message) || d.cancelled);
      });
    });
  }

  function magic(form) {
    var token = location.hash.slice(1);
    if (!token) return;
    document.getElementById("magic-token").value = decodeURIComponent(token);
    history.replaceState(null, "", location.pathname + location.search);
    document.querySelectorAll("form").forEach(function (f) { f.hidden = f !== form; });
    form.hidden = false;
  }

  var button = document.getElementById("passkey");
  if (button) passkey(button);
  var link = document.getElementById("magic-link");
  if (link) magic(link);
})();
