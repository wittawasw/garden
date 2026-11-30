const output = document.querySelector("[data-live]");
const directoryPicker = document.querySelector("[data-directory-picker]");
const codexSignIn = document.querySelector("[data-codex-sign-in]");

if (codexSignIn?.dataset.pending === "true") {
  const status = codexSignIn.querySelector("[data-sign-in-status]");
  const link = codexSignIn.querySelector("[data-sign-in-link]");
  const code = codexSignIn.querySelector("[data-sign-in-code]");
  const followSignIn = async () => {
    try {
      const response = await fetch(codexSignIn.dataset.codexSignIn);
      if (response.redirected) {
        window.location.assign(response.url);
        return;
      }
      if (response.ok) {
        const login = await response.json();
        status.textContent = login.Status || "Start sign-in again.";
        link.hidden = !login.URL;
        if (login.URL) link.href = login.URL;
        else link.removeAttribute("href");
        code.textContent = login.Code;
        code.hidden = !login.Code;
        if (!login.Pending) {
          if (login.Status === "Signed in with ChatGPT.") window.location.reload();
          return;
        }
      }
    } catch {
      // Retry while the sign-in is in progress.
    }
    window.setTimeout(followSignIn, 1000);
  };
  followSignIn();
}

if (directoryPicker) {
  const { csrf, path } = directoryPicker.form.elements;
  const status = directoryPicker.form.querySelector("[data-directory-status]");
  directoryPicker.hidden = false;
  directoryPicker.addEventListener("click", async () => {
    directoryPicker.disabled = true;
    status.hidden = true;
    status.textContent = "";
    try {
      const response = await fetch(directoryPicker.dataset.directoryPicker, {
        method: "POST",
        body: new URLSearchParams({ csrf: csrf.value }),
      });
      if (response.redirected) {
        window.location.assign(response.url);
        return;
      }
      if (response.status === 204) return;
      if (!response.ok) {
        status.textContent = (await response.text()).trim();
        status.hidden = false;
        return;
      }
      path.value = (await response.json()).path;
    } catch {
      status.textContent = "Could not open the folder chooser. Enter the repository path directly.";
      status.hidden = false;
    } finally {
      directoryPicker.disabled = false;
      directoryPicker.focus();
    }
  });
}

if (output) {
  const follow = async () => {
    try {
      const response = await fetch(output.dataset.live, {
        headers: { Accept: "application/json" },
      });
      if (response.redirected) {
        window.location.assign(response.url);
        return;
      }
      if (response.ok) {
        const result = await response.json();
        if (result.Status !== output.dataset.state) {
          window.location.reload();
          return;
        }
        const atEnd = output.scrollHeight - output.scrollTop - output.clientHeight < 24;
        if (result.Output && result.Output !== output.textContent) {
          output.textContent = result.Output;
          if (atEnd) output.scrollTop = output.scrollHeight;
        }
      }
    } catch {
      // The next request can reconnect after Garden restarts.
    }
    window.setTimeout(follow, 1500);
  };

  output.scrollTop = output.scrollHeight;
  window.setTimeout(follow, 500);
}
