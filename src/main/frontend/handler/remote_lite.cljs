(ns frontend.handler.remote-lite
  "On-demand page loading for the read-only remote web graph."
  (:require [clojure.string :as string]
            [frontend.config :as config]
            [frontend.date :as date]
            [frontend.db :as db]
            [frontend.format.block :as block]
            [frontend.state :as state]
            [frontend.util :as util]
            [goog.object :as gobj]
            [promesa.core :as p]))

(defonce *index (atom nil))
(defonce *parse-fn (atom nil))
(defonce *set-config-fn (atom nil))
(defonce *backlinks-fetched (atom #{}))

(defn set-hooks!
  [parse-fn set-config-fn]
  (reset! *parse-fn parse-fn)
  (reset! *set-config-fn set-config-fn))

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

(defn- build-index
  [paths]
  (let [path-set (set paths)
        page->path
        (reduce
         (fn [acc path]
           (cond
             (or (string/starts-with? path "pages/")
                 (string/starts-with? path "journals/")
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
     :loading {}}))

(defn init-index!
  [paths]
  (reset! *index (build-index paths)))

(defn path-for-page
  [name]
  (when-let [idx @*index]
    (when name
      (get-in idx [:page->path (page-key name)]))))

(defn loaded?
  [path]
  (boolean (get-in @*index [:loaded path])))

(defn- mark-loaded!
  [path]
  (swap! *index update :loaded conj path))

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
                                 (mark-loaded! path)
                                 true))
                       (p/catch (fn [e]
                                  (js/console.warn "remote-lite load failed:" path e)
                                  false))
                       (p/finally (fn [_]
                                    (swap! *index update :loading dissoc path))))]
            (swap! *index assoc-in [:loading path] pr)
            pr))))))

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
                     (string/starts-with? path "journals/"))
             (when-let [s (stem path)]
               (try
                 (block/page-name->map s true true)
                 (catch :default _ nil)))))
         paths)]
    (->> entries
         (reduce (fn [m e]
                   (assoc m (:block/name e) e))
                 {})
         vals
         vec)))

(defn start!
  [repo]
  (p/let [^js resp (js/fetch "/api/fs/readdir?dir=graph")
          data (when (.-ok resp) (.json resp))
          paths (vec (or (gobj/get data "paths") []))]
    (init-index! paths)
    (reset! *backlinks-fetched #{})
    (set! (.-__logseqRemoteLite js/window) true)
    (set! (.-__logseqRemoteIndexFast js/window) true)
    (let [bootstrap (bootstrap-paths @*index)]
      (p/let [_ (db/start-db-conn! repo)
              _ (state/set-current-repo! repo)
              config-content (p/let [content (fetch-file "logseq/config.edn")]
                               (when-let [set-config-fn @*set-config-fn]
                                 (set-config-fn repo content))
                               content)
              _ (p/let [stubs (page-stubs paths)]
                  (when (seq stubs)
                    (db/transact! repo stubs)))
              files (p/all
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
          (doseq [p bootstrap] (mark-loaded! p))
          (on-route! (state/get-route-match))
          true)))))

(defn load-search-matches!
  [q]
  (when (and (active?) (not (string/blank? q)))
    (let [repo (state/get-current-repo)]
      (p/let [^js resp (js/fetch (str "/api/fs/search-files?q=" (js/encodeURIComponent q)))
              data (when (.-ok resp) (.json resp))
              paths (vec (or (gobj/get data "paths") []))]
        (p/all (map #(load-path! repo %) (take 12 paths)))))))
