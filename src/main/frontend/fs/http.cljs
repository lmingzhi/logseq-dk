(ns frontend.fs.http
  "HTTP file system backend for a server-mounted graph.

   Browser frontends talk to the bridge server (same origin) over JSON/HTTP.
   The server owns the mounted graph directory; the browser never needs
   File System Access API handles."
  (:require [clojure.string :as string]
            [frontend.db :as db]
            [frontend.fs.protocol :as protocol]
            [logseq.common.path :as path]
            [promesa.core :as p]))

(def ^:private graph-name "graph")

(defn- build-url
  [url params]
  (let [qs (js/URLSearchParams.)]
    (doseq [[k v] params]
      (when (some? v)
        (.append qs (name k) (str v))))
    (str url "?" (.toString qs))))

(defn- parse-response
  [^js resp]
  (p/let [text (.text resp)]
    (if (.-ok resp)
      (if (string/blank? text)
        nil
        (try (js->clj (js/JSON.parse text) :keywordize-keys true)
             (catch :default _ text)))
      (p/rejected (ex-info (str "HTTP " (.-status resp) ": " text)
                           {:status (.-status resp)
                            :body text})))))

(defn- fetch-json
  ([url] (fetch-json "GET" url nil))
  ([method url body]
   (let [headers {"Accept" "application/json"}
         headers (if (some? body) (assoc headers "Content-Type" "application/json") headers)
         opts {:method method
               :headers headers}
         opts (if (some? body)
                (assoc opts :body (js/JSON.stringify (clj->js body)))
                opts)]
     (-> (js/fetch url (clj->js opts))
         (p/then parse-response)))))

(defn- fetch-text
  [url]
  (let [opts {:method "GET"
              :headers {"Accept" "text/plain, */*"}}]
    (-> (js/fetch url (clj->js opts))
        (p/then (fn [^js resp]
                  (p/let [text (.text resp)]
                    (if (.-ok resp)
                      text
                      (p/rejected (ex-info (str "HTTP " (.-status resp) ": " text)
                                           {:status (.-status resp)
                                            :body text})))))))))

(defn- to-rel
  "Convert dir/rpath (possibly prefixed with graph/) into a graph-relative path."
  [dir p]
  (let [p (str (or p ""))
        p (string/replace p "\\" "/")
        dir (some-> dir str (string/replace "\\" "/"))
        joined (if (and dir
                        (not (string/blank? dir))
                        (not (string/starts-with? p (str dir "/")))
                        (not (string/starts-with? p "/")))
                 (path/path-join dir p)
                 p)]
    (-> joined
        (string/replace #"^/+" "")
        (string/replace #"^graph/" ""))))

(defn- get-files-raw []
  (p/let [data (fetch-json (build-url "/api/fs/open-dir" {:dir graph-name}))
          files (or (:files data) [])]
    {:path (or (:path data) graph-name)
     :files (mapv (fn [f]
                    (assoc f :path (str graph-name "/"
                                        (string/replace (str (:path f)) #"^/+" ""))))
                  files)}))

(defrecord HttpFs []
  protocol/Fs
  (mkdir! [_this dir]
    (-> (fetch-json "POST" "/api/fs/mkdir" {:path (to-rel nil dir)})
        (p/catch (fn [_] nil))))

  (mkdir-recur! [this dir]
    (protocol/mkdir! this dir))

  (readdir [_this dir]
    (p/let [data (fetch-json (build-url "/api/fs/readdir" {:dir (or dir graph-name)}))
            paths (or (:paths data) data [])]
      (mapv (fn [p] (str (to-rel nil dir) "/" (string/replace (str p) #"^/+" "")))
            paths)))

  (unlink! [_this _repo fpath _opts]
    (fetch-json "POST" "/api/fs/unlink" {:path (to-rel nil fpath)}))

  (rmdir! [_this _dir]
    (p/resolved nil))

  (read-file [_this dir path _options]
    (fetch-text (build-url "/api/fs/read-file" {:path (to-rel dir path)})))

  (write-file! [_this repo dir rpath content _opts]
    (p/let [rel (to-rel dir rpath)
            resp (fetch-json "POST" "/api/fs/write-file"
                             {:path rel
                              :content content})
            mtime (or (:mtime resp) (js/Date.now))]
      (db/set-file-content! repo rpath content)
      (db/set-file-last-modified-at! repo rpath mtime)
      resp))

  (rename! [_this _repo old-path new-path]
    (fetch-json "POST" "/api/fs/rename"
                {:oldPath (to-rel nil old-path)
                 :newPath (to-rel nil new-path)}))

  (copy! [_this _repo old-path new-path]
    (fetch-json "POST" "/api/fs/copy"
                {:oldPath (to-rel nil old-path)
                 :newPath (to-rel nil new-path)}))

  (stat [_this fpath]
    (fetch-json (build-url "/api/fs/stat" {:path (to-rel nil fpath)})))

  (open-dir [_this dir]
    (p/let [{:keys [path files]} (get-files-raw)]
      {:path (or dir path)
       :files files}))

  (get-files [_this _dir]
    (p/let [{:keys [files]} (get-files-raw)]
      files))

  (watch-dir! [_this _dir _options]
    nil)

  (unwatch-dir! [_this _dir]
    nil))
