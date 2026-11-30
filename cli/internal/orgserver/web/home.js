"use strict";

// A command copies itself when clicked, and says so for two seconds.
for (const button of document.querySelectorAll(".command")) {
  const text = button.querySelector(".text");
  const mark = button.querySelector("use");
  let timer;
  button.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText(text.textContent);
    } catch {
      // No clipboard over plain HTTP: select the command so the person can copy it.
      return getSelection().selectAllChildren(text);
    }
    clearTimeout(timer);
    button.classList.add("copied");
    mark.setAttribute("href", "#i-check");
    document.getElementById("copy-status").textContent = "Copied to clipboard";
    timer = setTimeout(() => {
      button.classList.remove("copied");
      mark.setAttribute("href", "#i-copy");
      document.getElementById("copy-status").textContent = "";
    }, 2000);
  });
}
