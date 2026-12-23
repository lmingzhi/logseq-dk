(ns frontend.handler.remote-lite
  "On-demand page loading for the read-only remote web graph."
  (:require [clojure.string :as string]
            [frontend.config :as config]
            [frontend.date :as date]
            [frontend.handler.remote-user-state :as remote-user-state]
            [frontend.db :as db]
            [frontend.format.block :as block]
            [frontend.state :as state]
            [frontend.util :as util]
            [goog.object :as gobj]
            [promesa.core :as p]))

(defonce *index (atom nil))
(defonce *parse-fn (atom nil))
(defonce *set-config-fn (atom nil))
(defonce *rerender-fn (atom nil))
(defonce *backlinks-fetched (atom #{}))
(defonce *global-graph (atom nil))
(defonce *global-graph-loading (atom false))
(defonce *search-seq (atom 0))
(defonce *search-load-seq (atom 0))
(defonce *search-cache (atom {}))
(defonce max-loaded-pages 60)
(def ^:private search-debounce-ms 3000)
(def ^:private search-timeout-ms 3000)
(def ^:private search-cache-ttl-ms 60000)
(def ^:private max-search-cache 64)
(def ^:private max-search-paths 12)
(def timeout-result ::timeout)
(def stale-result :remote-lite/search-stale)

(defn set-hooks!
  ([parse-fn set-config-fn]
   (set-hooks! parse-fn set-config-fn nil))
  ([parse-fn set-config-fn rerender-fn]
   (reset! *parse-fn parse-fn)
   (reset! *set-config-fn set-config-fn)
   (reset! *rerender-fn rerender-fn)))

(defn active?
  []
  (and (exists? js/window)
       (true? (.-__logseqRemoteLite js/window))))

(defn- stem
  [path]
  (some-> path
          (string/split "/")
          last
          (string/replace #"\.(md|markdown|org|edn|css)$" "")))

(defn- page-key
  [name]
  (util/page-name-sanity-lc name))

(defn- journal-page-key
  [stem]
  (try
    (:block/name (block/page-name->map stem true true))
    (catch :default _
      nil)))

(defn- build-index
  [paths]
  (let [path-set (set paths)
        page->path
        (reduce
         (fn [acc path]
           (cond
             (string/starts-with? path "journals/")
             (if-let [s (stem path)]
               (if-let [k (or (journal-page-key s) (page-key s))]
                 (assoc acc k path)
                 acc)
               acc)
             (or (string/starts-with? path "pages/")
                 (string/starts-with? path "whiteboards/"))
             (if-let [s (stem path)]
               (assoc acc (page-key s) path)
               acc)
             :else acc))
         {}
         paths)]
    {:paths paths
     :path-set path-set
     :page->path page->path
     :loaded #{}
     :loading {}
     :loaded-order []
     :pinned #{}
     :view-pinned #{}
     :search-pinned #{}
     :max-loaded max-loaded-pages}))

(defn init-index!
  [paths]
  (reset! *index (build-index paths)))

(defn index-ready?
  []
  (some? @*index))

(defn path-for-page
  [name]
  (when-let [idx @*index]
    (when name
      (get-in idx [:page->path (page-key name)]))))

(defn loaded?
  [path]
  (boolean (get-in @*index [:loaded path])))

(defn- current-route-path
  []
  (let [route (state/get-route-match)
        route-name (get-in route [:data :name])
        name (get-in route [:path-params :name])]
    (when (and name (contains? #{:page :whiteboard} route-name))
      (path-for-page name))))

(defn- evict-old-pages!
  [repo]
  (when-let [idx @*index]
    (let [order (:loaded-order idx)
          limit (or (:max-loaded idx) max-loaded-pages)
          protected (into #{}
                          (remove nil?)
                          (concat (:pinned idx)
                                  (:view-pinned idx)
                                  (:search-pinned idx)
                                  [(current-route-path)]))]
      (when (> (count order) limit)
        (let [n-drop (- (count order) limit)
              drop (vec (take n-drop (remove protected order)))
              drop-set (set drop)
              tx (when (seq drop)
                   (concat (db/delete-files drop)
                           (mapcat (fn [p]
                                     (or (db/delete-blocks repo [p] false) []))
                                   drop)))
              kept-order (vec (remove drop-set order))]
          (when (seq tx)
            (db/transact! repo tx {:delete-files? true}))
          (swap! *index
                 (fn [m]
                   (-> m
                       (update :loaded #(apply disj % drop))
                       (assoc :loaded-order kept-order)
                       (update :loading #(apply dissoc % drop))))))))))

(defn- mark-loaded!
  [repo path]
  (swap! *index
         (fn [m]
           (-> m
               (update :loaded conj path)
               (update :loaded-order
                       (fn [order]
                         (if (some #{path} order)
                           order
                           (conj (vec order) path)))))))
  (evict-old-pages! repo))

(defn- fetch-text
  [url]
  (p/let [^js resp (js/fetch url)]
    (if (.-ok resp)
      (.text resp)
      (p/rejected (js/Error. (str "HTTP " (.-status resp) " " url))))))

(defn fetch-file
  [path]
  (fetch-text (str "/api/fs/read-file?path=" (js/encodeURIComponent path))))

(defn- wait-file-in-db
  [repo path]
  (letfn [(step [n]
            (cond
              (db/file-exists? repo path) (p/resolved true)
              (> n 80) (p/resolved true)
              :else (p/then (p/delay 50) (fn [_] (step (inc n))))))]
    (step 0)))

(defn load-path!
  [repo path]
  (when (and (active?) path repo)
    (let [idx @*index]
      (cond
        (not (:path-set idx path)) (p/resolved false)
        (loaded? path) (p/resolved true)
        :else
        (if-let [existing (get-in idx [:loading path])]
          existing
          (let [pr (-> (fetch-file path)
                       (p/then (fn [content]
                                 (when-let [parse-fn @*parse-fn]
                                   (parse-fn
                                    repo
                                    [{:file/path path
                                      :file/content content
                                      :file/last-modified-at (js/Date.now)}]
                                    {:refresh? true
                                     :re-render? true}))
                                 (wait-file-in-db repo path)))
                       (p/then (fn [_]
                                 (mark-loaded! repo path)
                                 true))
                       (p/catch (fn [e]
                                  (js/console.warn "remote-lite load failed:" path e)
                                  false))
                       (p/finally (fn [_]
                                    (swap! *index update :loading dissoc path))))]
            (swap! *index assoc-in [:loading path] pr)
            pr))))))

(defn clear-view-pinned!
  []
  (when @*index
    (swap! *index assoc :view-pinned #{})))

(defn clear-search-pins!
  []
  (when @*index
    (swap! *index assoc :search-pinned #{})))

(defn clear-search!
  []
  (swap! *search-seq inc)
  (swap! *search-load-seq inc)
  (clear-search-pins!))

(defn load-journal!
  [name]
  (when (and (active?) name)
    (let [repo (state/get-current-repo)
          route-name (get-in (state/get-route-match) [:data :name])]
      (when (contains? #{:home :all-journals} route-name)
        (when-let [path (path-for-page name)]
          (swap! *index update :view-pinned
                 (fn [pinned]
                   (conj (or pinned #{}) path)))
          (load-path! repo path))))))

(defn load-backlinks!
  [repo name]
  (when (and (active?) repo name)
    (when-not (contains? @*backlinks-fetched name)
      (swap! *backlinks-fetched conj name)
      (-> (p/let [^js resp (js/fetch (str "/api/fs/backlinks?name=" (js/encodeURIComponent name)))
                  data (when (.-ok resp) (.json resp))
                  paths (vec (or (gobj/get data "paths") []))]
            (p/all (map #(load-path! repo %) (take 8 paths))))
          (p/catch (fn [e]
                     (js/console.warn "remote-lite backlinks failed:" name e)))))))

(defn on-route!
  [route]
  (when (active?)
    (let [repo (state/get-current-repo)
          route-name (get-in route [:data :name])
          name (get-in route [:path-params :name])]
      (when-not (contains? #{:home :all-journals} route-name)
        (clear-view-pinned!))
      (when (and repo name (contains? #{:page :whiteboard} route-name))
        (when-let [path (path-for-page name)]
          (load-path! repo path)
          (when (= route-name :page)
            (load-backlinks! repo name))))))
  nil)

(defn- bootstrap-paths
  [idx]
  (let [paths (:path-set idx)
        journal-name (date/journal-title->default (date/today))
        journal-path (str "journals/" journal-name ".md")
        route (state/get-route-match)
        route-name (get-in route [:path-params :name])
        route-path (when route-name (path-for-page route-name))
        candidates (concat ["logseq/config.edn"
                            "pages/contents.md"
                            journal-path
                            "logseq/custom.css"]
                           (when route-path [route-path]))]
    (vec (distinct (filter paths candidates)))))

(defn- page-stubs
  [paths]
  (let [entries
        (keep
         (fn [path]
           (when (or (string/starts-with? path "pages/")
                     (string/starts-with? path "journals/")
                     (string/starts-with? path "whiteboards/"))
             (when-let [s (stem path)]
               (try
                 (let [m (block/page-name->map s true true)]
                   (if (string/starts-with? path "whiteboards/")
                     (assoc m :block/type "whiteboard")
                     m))
                 (catch :default _ nil)))))
         paths)]
    (->> entries
         (reduce (fn [m e]
                   (assoc m (:block/name e) e))
                 {})
         vals
         vec)))

(defn- warn-orphan-journal-stubs!
  []
  (when-let [idx @*index]
    (let [orphans (->> (:stubs idx)
                       (filter :block/journal?)
                       (map :block/name)
                       (remove #(get-in idx [:page->path (page-key %)])))]
      (when (seq orphans)
        (js/console.warn "remote-lite orphan journal stubs:"
                         (clj->js (vec orphans)))))))

(defn start!
  [repo]
  (p/let [^js resp (js/fetch "/api/fs/readdir?dir=graph")
          data (when (.-ok resp) (.json resp))
          paths (vec (or (gobj/get data "paths") []))]
    (reset! *backlinks-fetched #{})
    (reset! *global-graph nil)
    (reset! *global-graph-loading false)
    (reset! *search-seq 0)
    (reset! *search-load-seq 0)
    (reset! *search-cache {})
    (set! (.-__logseqRemoteLite js/window) true)
    (set! (.-__logseqRemoteIndexFast js/window) true)
    (p/let [_ (db/start-db-conn! repo)
            _ (state/set-current-repo! repo)
            config-content (p/let [content (fetch-file "logseq/config.edn")]
                             (when-let [set-config-fn @*set-config-fn]
                               (set-config-fn repo content))
                             content)
            _ (init-index! paths)
            _ (remote-user-state/init! repo)
            stubs (page-stubs paths)
            bootstrap (bootstrap-paths @*index)]
      (swap! *index assoc
             :pinned (set bootstrap)
             :stubs stubs)
      (warn-orphan-journal-stubs!)
      (when (seq stubs)
        (db/transact! repo stubs))
      (p/let [files (p/all
                     (map (fn [path]
                            (if (= path "logseq/config.edn")
                              (p/resolved {:file/path path
                                           :file/content config-content
                                           :file/last-modified-at (js/Date.now)})
                              (p/let [content (fetch-file path)]
                                {:file/path path
                                 :file/content content
                                 :file/last-modified-at (js/Date.now)})))
                          bootstrap))]
        (when-let [parse-fn @*parse-fn]
          (parse-fn
           repo files
           {:refresh? true
            :re-render? false}))
        (p/let [_ (p/all (map #(wait-file-in-db repo %) bootstrap))]
          (doseq [p bootstrap] (mark-loaded! repo p))
          (on-route! (state/get-route-match))
          true)))))

(defn global-graph-data
  []
  @*global-graph)

(defn ensure-global-graph!
  []
  (when (and (active?) (not @*global-graph) (not @*global-graph-loading))
    (reset! *global-graph-loading true)
    (-> (p/let [^js resp (js/fetch "/api/fs/graph")
                ^js data (when (.-ok resp) (.json resp))
                raw (when data
                      (let [^js pages-arr (gobj/get data "pages")
                            ^js links-arr (gobj/get data "links")
                            ^js tags-arr (gobj/get data "tags")]
                        {:pages (mapv (fn [i]
                                        (let [^js p (aget pages-arr i)]
                                          {:name (gobj/get p "name")
                                           :original (gobj/get p "original")
                                           :journal (boolean (gobj/get p "journal"))}))
                                      (range (alength pages-arr)))
                         :links (mapv (fn [i]
                                        (let [^js l (aget links-arr i)]
                                          [(aget l 0) (aget l 1)]))
                                      (range (alength links-arr)))
                         :tags (vec (array-seq tags-arr))}))]
          (when raw
            (reset! *global-graph raw))
          (when-let [f @*rerender-fn] (f)))
        (p/catch (fn [e]
                   (js/console.warn "remote-lite global graph failed:" e)))
        (p/finally (fn [_]
                     (reset! *global-graph-loading false))))))

(defn- current-search-seq?
  [seq-id]
  (= seq-id @*search-seq))

(defn- current-search-load?
  [load-id]
  (= load-id @*search-load-seq))

(defn- cached-search-page
  [q offset]
  (when-let [{:keys [ts page]} (get @*search-cache [q offset])]
    (when (< (- (js/Date.now) ts) search-cache-ttl-ms)
      page)))

(defn- remember-search-page!
  [q offset page]
  (swap! *search-cache
         (fn [cache]
           (let [cache (assoc cache [q offset] {:ts (js/Date.now) :page page})]
             (if (> (count cache) max-search-cache)
               (->> (sort-by (comp :ts val) cache)
                    (take-last max-search-cache)
                    (into {}))
               cache)))))

(defn- fetch-search-page
  [q offset]
  (let [url (str "/api/fs/search-files?q=" (js/encodeURIComponent q)
                 "&content_only=1&limit=" max-search-paths
                 "&offset=" offset)]
    (p/let [^js resp (js/fetch url)]
      (if (.-ok resp)
        (p/let [data (.json resp)
                paths (gobj/get data "paths")
                total (gobj/get data "total")
                resp-offset (gobj/get data "offset")
                has-more (gobj/get data "has_more")]
          (if (and (array? paths)
                   (number? total)
                   (number? resp-offset)
                   (boolean? has-more))
            {:paths (vec (take max-search-paths paths))
             :total total
             :offset resp-offset
             :limit (or (gobj/get data "limit") max-search-paths)
             :has-more? has-more}
            (p/rejected (js/Error. (str "invalid search page response " url)))))
        (p/rejected (js/Error. (str "HTTP " (.-status resp) " " url)))))))

(defn- search-page-for-query
  [q offset seq-id]
  (if-let [cached (cached-search-page q offset)]
    (p/resolved cached)
    (p/let [page (fetch-search-page q offset)]
      (if-not (current-search-seq? seq-id)
        stale-result
        (do
          (remember-search-page! q offset page)
          page)))))

(defn- search-page-work
  [repo q offset seq-id load-id]
  (p/let [page (search-page-for-query q offset seq-id)]
    (if (or (= page stale-result)
            (not (current-search-seq? seq-id))
            (not (current-search-load? load-id)))
      stale-result
      (let [paths (vec (take max-search-paths (:paths page)))]
        (when (seq paths)
          (swap! *index update :search-pinned
                 (fn [pinned] (into (or pinned #{}) paths))))
        (p/let [res (p/all (map #(load-path! repo %) paths))
                meta {:offset (:offset page)
                      :next-offset (+ (:offset page) (count paths))
                      :total (:total page)
                      :has-more? (:has-more? page)
                      :paths paths}]
          (cond
            (or (not (current-search-seq? seq-id))
                (not (current-search-load? load-id)))
            stale-result

            (some false? res)
            (do
              (js/console.warn "remote-lite search load partial:" q "offset" offset)
              (clear-search-pins!)
              (assoc meta :status :partial))

            :else
            (assoc meta :status :ok)))))))

(defn- failed-search-page
  [offset]
  {:status :failed
   :offset offset
   :next-offset offset
   :total nil
   :has-more? false
   :paths []})

(defn load-search-page!
  "Load one page (up to max-search-paths files) of content matches.
   offset=0 starts a new query: bumps the query token, clears search pins and
   debounces 250ms. offset>0 pages the same query: no debounce, keeps the query
   token and bumps the independent load token. Any response whose tokens expired
   resolves to stale-result without touching the next query or pins. The 3s
   timeout covers fetch plus file loading and invalidates late work. A page with
   one unreadable file still resolves :partial and advances next-offset."
  [q offset]
  (let [q (some-> q string/trim)
        offset (max 0 (int (or offset 0)))]
    (if (or (not (active?)) (string/blank? q))
      (p/resolved (failed-search-page offset))
      (let [repo (state/get-current-repo)
            first-page? (zero? offset)
            seq-id (if first-page?
                     (swap! *search-seq inc)
                     @*search-seq)
            load-id (swap! *search-load-seq inc)]
        (clear-search-pins!)
        (-> (if first-page?
              (p/delay search-debounce-ms)
              (p/resolved nil))
            (p/then
             (fn [_]
               (if (or (not (current-search-seq? seq-id))
                       (not (current-search-load? load-id)))
                 stale-result
                 (p/let [result (js/Promise.race
                                 #js [(search-page-work repo q offset seq-id load-id)
                                      (p/delay search-timeout-ms timeout-result)])]
                   (cond
                     (or (not (current-search-seq? seq-id))
                         (not (current-search-load? load-id)))
                     stale-result

                     (= result timeout-result)
                     (do
                       (swap! *search-load-seq inc)
                       (when first-page?
                         (swap! *search-seq inc))
                       (js/console.warn "remote-lite search timeout:" q "offset" offset)
                       (clear-search-pins!)
                       (failed-search-page offset))

                     :else result)))))
            (p/catch
             (fn [e]
               (if (or (not (current-search-seq? seq-id))
                       (not (current-search-load? load-id)))
                 stale-result
                 (do
                   (js/console.warn "remote-lite search failed:" q "offset" offset e)
                   (clear-search-pins!)
                   (failed-search-page offset))))))))))

(defn load-search-matches!
  "Compatibility entry used by other callers (e.g. sidebar search): loads the
   first page of content matches for the latest query."
  [q]
  (when (and (active?) (not (string/blank? q)))
    (p/let [res (load-search-page! q 0)]
      (if (map? res)
        (:status res)
        res))))
