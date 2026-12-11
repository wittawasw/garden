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


const agentProvider = document.querySelector('#agent-provider');
if (agentProvider) {
  const model = document.querySelector('#provider-model');
  const status = document.querySelector('#provider-model-status');
  const retry = document.querySelector('#provider-model-retry');
  const submit = agentProvider.form.querySelector('button[type="submit"]');
  const initialProvider = agentProvider.value;
  const initialModel = model.dataset.selected;
  let request;

  const loadModels = async () => {
    request?.abort();
    const provider = agentProvider.value;
    submit.disabled = true;
    retry.hidden = true;
    status.textContent = '';
    model.replaceChildren(new Option(provider ? 'Loading models…' : 'Choose a provider first', ''));
    if (!provider) return;

    const controller = new AbortController();
    request = controller;
    try {
      const response = await fetch('/settings/providers/' + encodeURIComponent(provider) + '/models', {
        signal: controller.signal,
        headers: { Accept: 'application/json' },
      });
      if (response.redirected) throw new Error('Your session expired. Reload the page.');
      if (!response.ok) throw new Error((await response.text()).trim());
      const models = await response.json();
      if (controller.signal.aborted) return;

      model.replaceChildren(new Option('Select a model', ''));
      for (const id of models) model.add(new Option(id, id));
      if (provider === initialProvider && models.includes(initialModel)) model.value = initialModel;
      submit.disabled = models.length === 0;
      if (models.length === 0) {
        status.textContent = 'The provider returned no models.';
        retry.hidden = false;
      }
    } catch (error) {
      if (controller.signal.aborted) return;
      model.replaceChildren(new Option('Models unavailable', ''));
      status.textContent = error.message || 'Could not load models.';
      retry.hidden = false;
    }
  };

  agentProvider.addEventListener('change', loadModels);
  retry.addEventListener('click', loadModels);
  loadModels();
}

const assistantChat = document.querySelector('#assistant-chat');
if (assistantChat) {
  const replies = document.querySelector('#assistant-replies');
  const status = document.querySelector('#chat-status');
  const scrollToLatest = () => { replies.scrollTop = replies.scrollHeight; };
  scrollToLatest();
  assistantChat.elements.message.addEventListener('keydown', (event) => {
    if (event.key === 'Enter' && !event.shiftKey && !event.isComposing) {
      event.preventDefault();
      assistantChat.requestSubmit();
    }
  });
  assistantChat.addEventListener('submit', async (event) => {
    event.preventDefault();
    const button = assistantChat.querySelector('button');
    if (button.disabled) return;
    button.disabled = true;
    const form = new URLSearchParams(new FormData(assistantChat));
    const message = form.get('message');
    replies.querySelector('.chat-empty')?.remove();
    status.textContent = 'Waiting for Assistant…';
    const question = document.createElement('p');
    question.textContent = message;
    const answer = document.createElement('p');
    const userLabel = document.createElement('strong');
    userLabel.textContent = 'You';
    const assistantLabel = document.createElement('strong');
    assistantLabel.textContent = 'Assistant';
    replies.append(userLabel, question, assistantLabel, answer);
    scrollToLatest();
    const display = (line) => {
      const update = JSON.parse(line);
      if (update.chat && !assistantChat.elements.chat.value) {
        const url = '/assistant?chat=' + update.chat;
        assistantChat.elements.chat.value = update.chat;
        window.history.replaceState(null, '', url);
        const link = document.createElement('a');
        link.href = url;
        link.textContent = Array.from(message.trim()).slice(0, 80).join('');
        link.setAttribute('aria-current', 'page');
        const item = document.createElement('li');
        item.append(link);
        document.querySelector('#assistant-chats').prepend(item);
      }
      if (update.error) throw new Error(update.error);
      if (update.text) {
        const atBottom = replies.scrollHeight - replies.scrollTop - replies.clientHeight < 32;
        status.textContent = 'Replying…';
        answer.append(document.createTextNode(update.text));
        if (atBottom) scrollToLatest();
      }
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
        if (response.status === 409) throw new Error('A reply is already in progress.');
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
      if (assistantChat.elements.message.value === message) assistantChat.elements.message.value = '';
    } catch (error) {
      answer.append(document.createTextNode(' ' + error.message));
    } finally {
      status.textContent = '';
      button.disabled = false;
    }
  });
}

for (const button of document.querySelectorAll("[data-copy-key]")) {
  button.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText(button.dataset.copyKey);
      button.textContent = "Copied";
    } catch {
      button.form.querySelector("input[readonly]").select();
    }
  });
}

for (const button of document.querySelectorAll("[data-copy-review]")) {
  button.addEventListener("click", async () => {
    const description = button.parentElement.querySelector("textarea");
    try {
      await navigator.clipboard.writeText(description.value);
      button.textContent = "Copied";
    } catch {
      description.select();
    }
  });
}

for (const button of document.querySelectorAll("[data-copy-host]")) {
  button.addEventListener("click", async () => {
    const field = document.getElementById(button.dataset.copyHost);
    try {
      await navigator.clipboard.writeText(field.value);
      button.textContent = "Copied";
    } catch {
      field.select();
    }
  });
}
