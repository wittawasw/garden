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

if (location.hash === "#assistant-settings") {
  document.querySelector("#assistant-settings")?.setAttribute("open", "");
}

const assistantChat = document.querySelector('#assistant-chat');
if (assistantChat) {
  const history = [];
  assistantChat.addEventListener('submit', async (event) => {
    event.preventDefault();
    const button = assistantChat.querySelector('button');
    if (button.disabled) return;
    button.disabled = true;
    const form = new URLSearchParams(new FormData(assistantChat));
    const message = form.get('message');
    form.set('history', JSON.stringify(history.slice(-12)));
    const replies = document.querySelector('#assistant-replies');
    const question = document.createElement('p');
    question.textContent = message;
    const answer = document.createElement('p');
    replies.append(question, answer);
    const display = (line) => {
      const update = JSON.parse(line);
      if (update.error) throw new Error(update.error);
      if (update.text) answer.append(document.createTextNode(update.text));
      if (update.draft) {
        const link = document.createElement('a');
        link.href = update.draft.url;
        link.textContent = update.draft.title;
        answer.append(document.createTextNode(' Draft created. '), link);
      }
    };
    try {
      const response = await fetch(assistantChat.action, {method: 'POST', body: form});
      if (!response.ok || !response.headers.get('Content-Type')?.includes('ndjson')) {
        throw new Error('Request failed. Check your session and assistant settings.');
      }
      const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
      let pending = '';
      while (true) {
        const {done, value} = await reader.read();
        if (done) break;
        const lines = (pending + value).split('\n');
        pending = lines.pop();
        for (const line of lines) if (line) display(line);
      }
      if (pending) display(pending);
      history.push({role: 'user', content: message}, {role: 'assistant', content: answer.textContent});
      assistantChat.elements.message.value = '';
    } catch (error) {
      answer.append(document.createTextNode(' ' + error.message));
    } finally {
      button.disabled = false;
    }
  });
}
