(ns frontend.handler
  "Main ns that handles application startup. Closest ns that we have to a
  system. Contains a couple of small system components"
  (:require [cljs.reader :refer [read-string]]
            [clojure.string :as string]
            [electron.ipc :as ipc]
            [electron.listener :as el]
            [frontend.components.block :as block]
            [frontend.components.editor :as editor]
            [frontend.components.page :as page]
            [frontend.components.reference :as reference]
            [frontend.components.whiteboard :as whiteboard]
            [frontend.config :as config]
            [frontend.context.i18n :as i18n :refer [t]]
            [frontend.db :as db]
            [frontend.db.conn :as conn]
            [frontend.db.persist :as db-persist]
            [frontend.db.react :as react]
            [frontend.error :as error]
            [frontend.extensions.srs :as srs]
            [frontend.handler.command-palette :as command-palette]
            [frontend.handler.events :as events]
            [frontend.handler.file :as file-handler]
            [frontend.handler.global-config :as global-config-handler]
            [frontend.handler.notification :as notification]
            [frontend.handler.page :as page-handler]
            [frontend.handler.plugin-config :as plugin-config-handler]
            [frontend.handler.repo :as repo-handler]
            [frontend.handler.remote-lite :as remote-lite]
            [frontend.handler.remote-user-state :as remote-user-state]
            [frontend.handler.web.nfs :as web-nfs]
            [frontend.handler.repo-config :as repo-config-handler]
            [frontend.handler.ui :as ui-handler]
            [frontend.handler.user :as user-handler]
            [frontend.idb :as idb]
            [frontend.mobile.util :as mobile-util]
            [frontend.modules.instrumentation.core :as instrument]
            [frontend.modules.outliner.datascript :as outliner-db]
            [frontend.modules.outliner.file :as file]
            [frontend.modules.shortcut.core :as shortcut]
            [frontend.state :as state]
            [frontend.ui :as ui]
            [frontend.util :as util]
            [frontend.util.persist-var :as persist-var]
            [goog.object :as gobj]
            [lambdaisland.glogi :as log]
            [promesa.core :as p]
            [frontend.mobile.core :as mobile]))

(defn- set-global-error-notification!
  []
  (set! js/window.onerror
        (fn [message, _source, _lineno, _colno, error]
          (when-not (error/ignored? message)
            (js/console.error message)
            (log/error :exception error)))))
            ;; (notification/show!
            ;;  (str "message=" message "\nsource=" source "\nlineno=" lineno "\ncolno=" colno "\nerror=" error)
            ;;  :error
            ;;  ;; Don't auto-hide
            ;;  false)


(declare remote-web-graph?)

(defn- remote-readonly-fast?
  []
  (and (remote-web-graph?)
       (exists? js/window)
       (true? (.-__logseqRemoteIndexFast js/window))))

(defn- watch-for-date!
  []
  (let [f (fn []
            #_:clj-kondo/ignore
            (let [repo (state/get-current-repo)]
              (when (and (not (state/nfs-refreshing?))
                         (not (contains? (:file/unlinked-dirs @state/state)
                                         (config/get-repo-dir repo))))
                ;; Don't create the journal file until user writes something
                (page-handler/create-today-journal!))))]
    (f)
    (js/setInterval f 5000)))

(defn- instrument!
  []
  (let [total (srs/get-srs-cards-total)]
    (state/set-state! :srs/cards-due-count total)))

(defn restore-and-setup!
  [repos]
  (when-let [repo (or (state/get-current-repo) (:url (first repos)))]
    (-> (db/restore! repo)
        (p/then
         (fn []
           ;; try to load custom css only for current repo
           (ui-handler/add-style-if-exists!)

           (->
            (p/do! (repo-config-handler/start {:repo repo})
                   (when (config/global-config-enabled?)
                     (global-config-handler/start {:repo repo}))
                   (when (config/plugin-config-enabled?)
                     (plugin-config-handler/start)))
            (p/finally
              (fn []
                ;; install after config is restored
                (shortcut/refresh!)

                (cond
                  (and (not (seq (db/get-files config/local-repo)))
                       ;; Not native local directory
                       (not (some config/local-db? (map :url repos)))
                       (not (mobile-util/native-platform?)))
                  ;; will execute `(state/set-db-restoring! false)` inside
                  (repo-handler/setup-local-repo-if-not-exists!)

                  :else
                  (state/set-db-restoring! false)))))))
        (p/then
         (fn []
           (js/console.log "db restored, setting up repo hooks")

           (state/pub-event! [:modal/nfs-ask-permission])

           (page-handler/init-commands!)

           (when-not (remote-readonly-fast?)
             (watch-for-date!))
           (when-not (remote-readonly-fast?)
             (file-handler/watch-for-current-graph-dir!))
           (state/pub-event! [:graph/restored (state/get-current-repo)])))
        (p/catch (fn [error]
                   (log/error :exception error))))))

(defn- handle-connection-change
  [e]
  (let [online? (= (gobj/get e "type") "online")]
    (state/set-online! online?)))

(defn set-network-watcher!
  []
  (js/window.addEventListener "online" handle-connection-change)
  (js/window.addEventListener "offline" handle-connection-change))

(defn enable-datalog-console
  "Enables datalog console in browser provided by https://github.com/homebaseio/datalog-console"
  []
  (js/document.documentElement.setAttribute "__datalog-console-remote-installed__" true)
  (.addEventListener js/window "message"
                     (fn [event]
                       (let [db (conn/get-db)]
                         (when-let [devtool-message (gobj/getValueByKeys event "data" ":datalog-console.client/devtool-message")]
                           (let [msg-type (:type (read-string devtool-message))]
                             (case msg-type

                               :datalog-console.client/request-whole-database-as-string
                               (.postMessage js/window #js {":datalog-console.remote/remote-message" (pr-str db)} "*")

                               nil)))))))

(defn clear-cache!
  []
  (notification/show! "Clearing..." :warning false)
  (p/let [_ (when (util/electron?)
              (ipc/ipc "clearCache"))
          _ (idb/clear-local-storage-and-idb!)]
    (js/setTimeout
     (fn [] (if (util/electron?)
              (ipc/ipc :reloadWindowPage)
              (js/window.location.reload)))
     2000)))

;; FIXME: Another get-repos implementation at src\main\frontend\handler\repo.cljs
(defn- remote-web-graph?
  "Remote HTTP FS mode is used by the non-Electron, non-mobile web deployment."
  []
  (and (not (util/electron?))
       (not (mobile-util/native-platform?))))

(declare get-repos-original)

(defn- get-repos
  []
  (if (remote-web-graph?)
    (p/resolved [{:url "logseq_local_graph" :nfs? true}])
    (get-repos-original)))

(defn- get-repos-original
  []
  (p/let [nfs-dbs (db-persist/get-all-graphs)]
    ;; TODO: Better IndexDB migration handling
    (cond
      (and (mobile-util/native-platform?)
           (some #(or (string/includes? % " ")
                      (string/includes? % "logseq_local_/")) nfs-dbs))
      (do (notification/show! ["DB version is not compatible, please clear cache then re-add your graph back."
                               (ui/button
                                (t :settings-page/clear-cache)
                                :class    "ui__modal-enter"
                                :class    "text-sm p-1"
                                :on-click clear-cache!)] :error false)
          {:url config/local-repo
           :example? true})

      (seq nfs-dbs)
      (map (fn [db] {:url db :nfs? true}) nfs-dbs)

      :else
      [{:url config/local-repo
        :example? true}])))

(defn- register-components-fns!
  []
  (state/set-page-blocks-cp! page/page-blocks-cp)
  (state/set-component! :block/linked-references reference/block-linked-references)
  (state/set-component! :whiteboard/tldraw-preview whiteboard/tldraw-preview)
  (state/set-component! :block/single-block block/single-block-cp)
  (state/set-component! :block/container block/block-container)
  (state/set-component! :block/embed block/block-embed)
  (state/set-component! :editor/box editor/box)
  (command-palette/register-global-shortcut-commands))

(reset! db/*db-listener outliner-db/after-transact-pipelines)

(def ^:private remote-index-marker-key "logseq-remote-index-marker-v3")
(def ^:private remote-index-idb-key "logseq-db/logseq_local_graph")

(defn- remote-index-export-mode?
  []
  (and (exists? js/window)
       (string/includes? (str (.-search js/location)) "index_export=1")))

(defn- read-index-marker
  []
  (try
    (when-let [raw (.getItem js/localStorage remote-index-marker-key)]
      (let [d (js/JSON.parse raw)]
        {:graph_rev (gobj/get d "graph_rev")
         :app_build (gobj/get d "app_build")}))
    (catch :default _ nil)))

(defn- write-index-marker!
  [graph-rev app-build]
  (when (and graph-rev app-build)
    (.setItem js/localStorage remote-index-marker-key
              (js/JSON.stringify (clj->js {:graph_rev graph-rev :app_build app-build})))))

(defn- marker-matches?
  [marker graph-rev app-build]
  (and (map? marker)
       (seq graph-rev)
       (seq app-build)
       (= graph-rev (:graph_rev marker))
       (= app-build (:app_build marker))))

(defn- fetch-remote-json
  [url]
  (-> (js/fetch url (clj->js {:cache "no-store"}))
      (p/then (fn [^js r]
                (if (.-ok r)
                  (.json r)
                  (throw (js/Error. (str "HTTP " (.-status r) " " url))))))
      (p/then (fn [^js d] (js->clj d :keywordize-keys true)))
      (p/catch (fn [e]
                 (js/console.warn "Remote JSON unavailable:" url e)
                 nil))))

(defn- array-buffer-sha256
  [buf]
  (p/let [digest (js/crypto.subtle.digest "SHA-256" buf)
          ^js arr (js/Uint8Array. digest)]
    (->> (range (.-length arr))
         (map (fn [i] (.padStart (.toString (aget arr i) 16) 2 "0")))
         (apply str))))

(defn- hydrate-index-snapshot!
  [status]
  (p/let [_ (when-not (and (exists? js/crypto) (.-subtle js/crypto))
              (throw (js/Error. "crypto.subtle unavailable")))
          ^js resp (js/fetch "/api/index/snapshot" (clj->js {:cache "no-store"}))
          _ (when-not (.-ok resp)
              (throw (js/Error. (str "snapshot HTTP " (.-status resp)))))
          buf (.arrayBuffer resp)
          actual-size (.-byteLength buf)
          expected-size (int (:size status))
          _ (when (not= actual-size expected-size)
              (throw (js/Error. (str "snapshot size mismatch " actual-size " != " expected-size))))
          actual-sha (array-buffer-sha256 buf)
          expected-sha (string/lower-case (str (:sha256 status)))
          _ (when (not= actual-sha expected-sha)
              (throw (js/Error. (str "snapshot sha256 mismatch " actual-sha " != " expected-sha))))
          text (.decode (js/TextDecoder.) buf)
          _ (idb/set-item! remote-index-idb-key text)
          _ (write-index-marker! (:graph_rev status) (:app_build status))]
    true))

(defn start!
  [render]
  (set-global-error-notification!)

  (set! js/window.onhashchange #(state/hide-custom-context-menu!)) ;; close context menu when page navs
  (register-components-fns!)
  (user-handler/restore-tokens-from-localstorage)
  (state/set-db-restoring! true)
  (when (and (remote-web-graph?)
             (not (string/includes? (str (.-search js/location)) "full_db=1")))
    (set! (.-__logseqRemoteLite js/window) true)
    (set! (.-__logseqRemoteIndexFast js/window) true))
  (when (util/electron?)
    (el/listen!))
  (render)
  (i18n/start)
  (instrument/init)
  (state/set-online! js/navigator.onLine)
  (set-network-watcher!)

  (util/indexeddb-check?
   (fn [_error]
     (notification/show! "Sorry, it seems that your browser doesn't support IndexedDB, we recommend to use latest Chrome(Chromium) or Firefox(Non-private mode)." :error false)
     (state/set-indexedb-support! false)))
  (idb/start)

  (react/run-custom-queries-when-idle!)

  (events/run!)

  (p/do!
   (when (remote-index-export-mode?)
     (set! (.-__logseqExportIndex js/window)
           (fn []
             (when-let [db (db/get-db "logseq_local_graph")]
               (db/db->string db)))))
   (when (mobile-util/native-platform?)
     (mobile/mobile-preinit))
   (if (remote-index-export-mode?)
     (p/let [_ (state/set-current-repo! "logseq_local_graph")
             _ (state/set-state! [:nfs/user-granted? "logseq_local_graph"] true)
             _ (state/set-repos! [{:url "logseq_local_graph" :nfs? true}])
             _ (mobile-util/hide-splash)
             _ (state/set-db-restoring! false)
             _ (web-nfs/ls-dir-files-with-path!
                "graph"
                {:ok-handler (fn [] (shortcut/refresh!))})]
       nil)
     (let [lite? (and (remote-web-graph?)
                      (not (string/includes? (str (.-search js/location)) "full_db=1")))]
       (if lite?
         (-> (p/let [_ (remote-lite/set-hooks! repo-handler/parse-files-and-load-to-db!
                                               repo-config-handler/set-repo-config-state!
                                               ui-handler/re-render-root!)
                     _ (state/set-current-repo! "logseq_local_graph")
                     _ (state/set-state! [:nfs/user-granted? "logseq_local_graph"] true)
                     _ (state/set-repos! [{:url "logseq_local_graph" :nfs? true}])
                     _ (mobile-util/hide-splash)
                     _ (state/set-db-restoring! false)
                     _ (remote-lite/start! "logseq_local_graph")]
               (shortcut/refresh!)
               (page-handler/init-commands!)
               (state/pub-event! [:graph/restored "logseq_local_graph"]))
             (p/catch (fn [e]
                        (js/console.error "Remote lite startup failed, reloading full mode:" e)
                        (reset! remote-lite/*index nil)
                        (set! (.-__logseqRemoteLite js/window) false)
                        (set! (.-__logseqRemoteIndexFast js/window) false)
                        (set! (.-href js/location) "/?full_db=1"))))
         (-> (p/let [repos (get-repos)
                 _ (when (remote-web-graph?)
                     (state/set-current-repo! "logseq_local_graph")
                     (state/set-state! [:nfs/user-granted? "logseq_local_graph"] true))
                 _ (state/set-repos! repos)
                 _ (mobile-util/hide-splash) ;; hide splash as early as ui is stable
                 _ (when (remote-web-graph?)
                     (p/let [status (fetch-remote-json "/api/index/status")
                             local-db? (idb/has-item? remote-index-idb-key)
                             marker (read-index-marker)
                             usable? (and (:available status)
                                          (:graph_rev status)
                                          (:app_build status))
                             need-hydrate? (and usable?
                                                (or (not (marker-matches? marker (:graph_rev status) (:app_build status)))
                                                    (not local-db?)))
                             hydrated? (when need-hydrate?
                                         (-> (hydrate-index-snapshot! status)
                                             (p/then (fn [_]
                                                       (js/console.log "Hydrated index snapshot" (:graph_rev status))
                                                       true))
                                             (p/catch (fn [e]
                                                        (js/console.warn "Index snapshot hydrate failed, will fall back:" e)
                                                        false))))
                             fast? (and usable?
                                        (or hydrated?
                                            (and local-db?
                                                 (marker-matches? marker (:graph_rev status) (:app_build status)))))]
                       (set! (.-__logseqRemoteIndexFast js/window) (boolean fast?))))
                 _ (-> (restore-and-setup! repos)
                       (p/catch (fn [e]
                                  (js/console.error "Restore graph failed:" e)
                                  (state/set-db-restoring! false))))
                 _ (when (remote-web-graph?)
                     (remote-user-state/init! "logseq_local_graph"))
                 _ (when (remote-web-graph?)
                     (p/let [version (fetch-remote-json "/api/version")
                             remote-rev (:graph_rev version)
                             app-build (:app_build version)
                             marker (read-index-marker)
                             db-ok? (and (seq (db/get-files "logseq_local_graph"))
                                         (not (string/blank? (or (db/get-file "logseq_local_graph" "logseq/config.edn") ""))))
                             stale? (and remote-rev
                                         (not (marker-matches? marker remote-rev app-build)))]
                       (when (and (or (not db-ok?) stale?)
                                  (not (state/unlinked-dir? "graph")))
                         (web-nfs/ls-dir-files-with-path!
                          "graph"
                          {:ok-handler (fn [] (shortcut/refresh!))}))))]
           (when (mobile-util/native-platform?)
             (state/restore-mobile-theme!)))
         (p/catch (fn [e]
                    (js/console.error "Error while restoring repos: " e)))
         (p/finally (fn []
                      (state/set-db-restoring! false)))))))

   (db/run-batch-txs!)
   (file/<ratelimit-file-writes!)
   (util/<app-wake-up-from-sleep-loop (atom false))

   (when config/dev?
     (enable-datalog-console))
   (persist-var/load-vars)
   (js/setTimeout instrument! (* 60 1000))))

(defn stop! []
  (prn "stop!"))

(defn quit-and-install-new-version!
  []
  (p/let [_ (el/persist-dbs!)
          _ (ipc/invoke "set-quit-dirty-state" false)]
    (ipc/ipc :quitAndInstall)))
