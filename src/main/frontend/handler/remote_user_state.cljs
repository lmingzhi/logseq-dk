(ns frontend.handler.remote-user-state
  "Persist user UI state (favorites, recent pages, recent searches) through the
   remote bridge's /api/user-state endpoint. The state file lives outside the
   read-only graph, so note documents stay untouched."
  (:require [clojure.string :as string]
            [frontend.db :as db]
            [frontend.state :as state]
            [goog.object :as gobj]
            [promesa.core :as p]))

(def ^:private storage-key "logseq-remote-user-state-v1")
(def ^:private save-debounce-ms 300)
(defonce *state (atom {:favorites []
                       :recent-pages []
                       :recent-searches []}))
(defonce *enabled? (atom false))
(defonce *loaded? (atom false))
(defonce *load-promise (atom nil))
(defonce *save-timer (atom nil))

(defn enabled?
  []
  @*enabled?)

(defn- strings-array
  [x]
  (if (array? x)
    (->> (array-seq x)
         (filter string?)
         (vec))
    []))

(defn- payload->state
  [^js data]
  {:favorites (strings-array (gobj/get data "favorites"))
   :recent-pages (strings-array (gobj/get data "recent_pages"))
   :recent-searches (strings-array (gobj/get data "recent_searches"))})

(defn- state->payload
  [{:keys [favorites recent-pages recent-searches]}]
  #js {:favorites (clj->js (vec (filter string? favorites)))
       :recent_pages (clj->js (vec (filter string? recent-pages)))
       :recent_searches (clj->js (vec (filter string? recent-searches)))})

(defn- read-local-state
  []
  (try
    (when-let [raw (js/localStorage.getItem storage-key)]
      (payload->state (js/JSON.parse raw)))
    (catch :default _
      nil)))

(defn- write-local-state!
  [payload]
  (try
    (js/localStorage.setItem storage-key (js/JSON.stringify payload))
    (catch :default _
      nil)))

(defn- apply-to-app!
  [repo st]
  (when repo
    (state/set-state! [:config repo :favorites] (:favorites st))
    (when (seq (:recent-pages st))
      (db/set-key-value repo :recent/pages (:recent-pages st)))
    (when (seq (:recent-searches st))
      (db/set-key-value repo :recent/search (:recent-searches st)))))

(defn- flush-save!
  []
  (when @*enabled?
    (let [payload (state->payload @*state)]
      (write-local-state! payload)
      (-> (js/fetch "/api/user-state"
                    #js {:method "POST"
                         :headers #js {"Content-Type" "application/json"}
                         :body (js/JSON.stringify payload)})
          (p/then (fn [^js resp]
                    (when-not (.-ok resp)
                      (js/console.warn "remote-user-state save failed:" (.-status resp)))))
          (p/catch (fn [e]
                     (js/console.warn "remote-user-state save failed:" e)))))))

(defn- schedule-save!
  []
  (when @*enabled?
    (when-let [t @*save-timer]
      (js/clearTimeout t))
    (reset! *save-timer
            (js/setTimeout (fn []
                             (reset! *save-timer nil)
                             (flush-save!))
                           save-debounce-ms))))

(defn- fetch-remote-state
  []
  (-> (js/fetch "/api/user-state" #js {:cache "no-store"})
      (p/then (fn [^js resp]
                (if (.-ok resp)
                  (p/let [data (.json resp)]
                    (payload->state data))
                  (p/rejected (js/Error. (str "user-state HTTP " (.-status resp)))))))
      (p/catch (fn [e]
                 (js/console.warn "remote-user-state load failed, using local cache:" e)
                 (or (read-local-state)
                     {:favorites []
                      :recent-pages []
                      :recent-searches []})))))

(defn init!
  "Load persisted user state once for the remote web graph and merge it into the
   app (favorites config, recent pages/search DB kv). Returns a promise."
  [repo]
  (when (and (exists? js/window) repo)
    (reset! *enabled? true)
    (let [load-pr (fetch-remote-state)]
      (reset! *load-promise load-pr)
      (p/let [fetched load-pr
              config-favorites (->> (:favorites (state/get-config repo))
                                    (filter string?)
                                    (vec))
              seed-favorites? (and (empty? (:favorites fetched))
                                   (seq config-favorites))
              st (if seed-favorites?
                   (assoc fetched :favorites config-favorites)
                   fetched)]
        (reset! *state st)
        (reset! *loaded? true)
        (apply-to-app! repo st)
        (when seed-favorites?
          (schedule-save!))
        st))))

(defn override-config
  "Keep the persisted favorites override when repo config is restored later."
  [config]
  (if (and @*loaded? (map? config))
    (assoc config :favorites (:favorites @*state))
    config))

(defn set-favorites!
  [favorites]
  (let [favorites (->> favorites
                       (filter string?)
                       (map str)
                       (vec))]
    (swap! *state assoc :favorites favorites)
    (state/set-state! [:config (state/get-current-repo) :favorites] favorites)
    (schedule-save!)))

(defn save-recent-pages!
  [pages]
  (when @*enabled?
    (let [pages (->> pages
                     (filter string?)
                     (map str)
                     (vec))]
      (swap! *state assoc :recent-pages pages)
      (schedule-save!))))

(defn add-recent-search!
  [q]
  (when (and @*enabled? (not (string/blank? q)))
    (let [q (string/trim q)
          repo (state/get-current-repo)
          current (or (db/get-key-value repo :recent/search) [])
          next (vec (take 10 (distinct (cons q (filter string? current)))))]
      (swap! *state assoc :recent-searches next)
      (db/set-key-value repo :recent/search next)
      (schedule-save!))))
