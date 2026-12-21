(() => {
  "use strict";

  const modal = document.getElementById("deleteModal");
  if (!modal) {
    return;
  }

  modal.addEventListener("show.bs.modal", (event) => {
    const button = event.relatedTarget;
    if (!button) {
      return;
    }

    const trackingID = button.getAttribute("data-bs-tracking-id") || "";
    const description = button.getAttribute("data-bs-description") || "";
    const provider = button.getAttribute("data-bs-provider") || "";

    modal.querySelector(".modal-title").textContent = `Delete ${description}?`;
    modal.querySelector(".modal-body p").textContent = `${provider} ${trackingID}`;
    modal.querySelector("[data-delete-form]").action =
      `/delete?id=${encodeURIComponent(trackingID)}`;
  });
})();
