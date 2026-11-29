// Progressive enhancement for file drop zones and one-time secret copy buttons.
// Every workflow remains fully functional without JavaScript.
(function () {
  "use strict";

  function formatSize(bytes) {
    if (bytes < 1024) return bytes + " B";
    if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(1) + " KB";
    return (bytes / (1024 * 1024)).toFixed(1) + " MB";
  }

  document.querySelectorAll(".drop").forEach(function (zone) {
    var input = zone.querySelector('input[type="file"]');
    if (!input) return;

    var status = document.createElement("p");
    status.className = "drop-list muted";
    input.insertAdjacentElement("afterend", status);

    function showFiles(files) {
      if (!files || !files.length) {
        status.textContent = "";
        return;
      }
      var names = [];
      for (var i = 0; i < files.length; i++) {
        names.push(files[i].name + " (" + formatSize(files[i].size) + ")");
      }
      status.textContent = "Selected: " + names.join(", ");
    }

    input.addEventListener("change", function () {
      showFiles(input.files);
    });

    ["dragenter", "dragover"].forEach(function (evt) {
      zone.addEventListener(evt, function (e) {
        e.preventDefault();
        e.stopPropagation();
        zone.classList.add("dragover");
      });
    });

    ["dragleave", "dragend", "drop"].forEach(function (evt) {
      zone.addEventListener(evt, function (e) {
        e.preventDefault();
        e.stopPropagation();
        zone.classList.remove("dragover");
      });
    });

    zone.addEventListener("drop", function (e) {
      if (!e.dataTransfer || !e.dataTransfer.files || !e.dataTransfer.files.length) return;
      try {
        var dt = new DataTransfer();
        var limit = input.multiple ? e.dataTransfer.files.length : 1;
        for (var i = 0; i < limit; i++) {
          dt.items.add(e.dataTransfer.files[i]);
        }
        input.files = dt.files;
        showFiles(input.files);
      } catch (_) {
        // Older browser fallback: user can still pick files via input.
      }
    });
  });

  document.querySelectorAll("[data-copy-target]").forEach(function (btn) {
    btn.addEventListener("click", function () {
      var id = btn.getAttribute("data-copy-target");
      var el = id ? document.getElementById(id) : null;
      if (!el) return;
      var val = el.value || el.textContent || "";
      if (!val || !navigator.clipboard) return;
      navigator.clipboard.writeText(val).then(function () {
        var orig = btn.textContent;
        btn.textContent = "Copied";
        setTimeout(function () {
          btn.textContent = orig;
        }, 1800);
      }).catch(function () {});
    });
  });
})();
